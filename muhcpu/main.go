// muhcpu - a small, dependency-free CPU information tool with original art.
//
// Build:
//
//	CGO_ENABLED=0 go build -o muhcpu main.go
//
// Only the Go standard library is used. There is no CPUID instruction, no cgo,
// no go.mod and no external command: all facts come from /proc/cpuinfo and
// /sys/devices/system/cpu. Anything that cannot be established from those
// files is reported as "unknown" rather than guessed.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"math/bits"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unsafe"
)

const (
	toolName    = "muhcpu"
	toolVersion = "1.0"
	unknown     = "unknown"
	sysCPUBase  = "/sys/devices/system/cpu"
	// Linux asm-generic TIOCGWINSZ; identical on x86_64 and arm64.
	tiocgwinsz = 0x5413
)

// ---------------------------------------------------------------------------
// MICROARCHITECTURE / PROCESS NODE TABLE
// ---------------------------------------------------------------------------
// Only entries we are confident about are included; everything else falls
// back to "unknown" by design. Sources:
//
//   - Intel® 64 and IA-32 Architectures Developer's Manual, Vol. 4,
//     Table 2-1 ("CPUID Signature Values of Recent Processors"): family/model.
//   - Intel ARK product specification pages (ark.intel.com): "Intel 7" naming
//     (formerly 10 nm Enhanced SuperFin) and P/E core codenames.
//   - AMD CPUID Specification, Publication 25481: family/model values.
//   - Arm Architecture Reference Manual and Neoverse TRMs: CPU part numbers.
type uarchEntry struct {
	vendor  string
	family  int
	models  []int
	uarch   string
	process string
	pName   string
	eName   string
	hybrid  bool
	pFMA    int
	eFMA    int
}

var uarchTable = []uarchEntry{
	{"GenuineIntel", 6, []int{0x97, 0x9a}, "Alder Lake", "Intel 7 (10 nm ESF)", "Golden Cove", "Gracemont", true, 2, 1},
	{"GenuineIntel", 6, []int{0xb7, 0xba}, "Raptor Lake", "Intel 7 (10 nm ESF)", "Raptor Cove", "Gracemont", true, 2, 1},
	{"AuthenticAMD", 0x19, []int{0x01}, "Zen 4", "TSMC N5 (CCD) / N6 (I/O)", "", "", false, 2, 2},
}

type armEntry struct {
	implementer int
	part        int
	name        string
}

var armTable = []armEntry{
	{0x41, 0xd0c, "Neoverse N1"},
	{0x41, 0xd0d, "Neoverse N2"},
	{0x41, 0xd0e, "Neoverse V1"},
}

func lookupUarch(vendor string, family, model int) *uarchEntry {
	for i := range uarchTable {
		e := &uarchTable[i]
		if e.vendor != vendor || e.family != family {
			continue
		}
		for _, m := range e.models {
			if m == model {
				return e
			}
		}
	}
	return nil
}

func lookupARM(implementer, part int) string {
	for _, e := range armTable {
		if e.implementer == implementer && e.part == part {
			return e.name
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// PEAK FLOP/s MODEL
// ---------------------------------------------------------------------------
// We report a *theoretical* floating-point peak, not a measured one:
//
//   peak = SUM_over_core_groups( cores * max_freq_Hz * lanes * ops * fma_units )
//
// lanes    = widest packed FP32 vector: AVX-512=16, AVX/AVX2=8, SSE/NEON=4.
// ops      = 2 when an FMA instruction is available (one multiply + one add
//             per lane per cycle), otherwise 1.
// fma_units= number of FP32 FMA execution units per core. For the hybrid
//            Intel entries above we use P=2, E=1; Zen 4 uses 2. Anything else
//            uses the conservative default of 1.
//
// Assumptions (stated explicitly because they are not readable from sysfs):
//  1. The CPU sustains its hardware maximum frequency on every core in the
//     group, with no thermal/power throttling and no AVX frequency offset.
//  2. One FMA instruction retires per unit per cycle with full pipelining.
//  3. FP32 is reported; FP64 uses half the FP32 lanes (and is printed as a
//     second, separate figure).
//  4. SVE vector length is not exposed by sysfs, so peak is "unknown" on SVE
//    -only cores rather than guessed.
//  5. Caches, memory bandwidth, hyperthreading and turbo sharing are ignored.
//  6. A hybrid group with an unknown max frequency makes the whole peak
//     unknown instead of silently using a partial number.
//
// If any group's frequency is unknown, the peak is "unknown".

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

func readTrim(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

func readInt(path string) (int, bool) {
	s, ok := readTrim(path)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

func atoi(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return -1
	}
	return n
}

func parseHexField(s string) int {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "0x")
	s = strings.TrimPrefix(s, "0X")
	n, err := strconv.ParseInt(s, 16, 64)
	if err != nil {
		return -1
	}
	return int(n)
}

func parseSize(s string) (int, bool) {
	s = strings.TrimSpace(strings.ToUpper(s))
	s = strings.TrimSuffix(s, "B") // /proc/cpuinfo uses "KB", sysfs uses "K"
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	mult := 1
	for _, su := range []struct {
		suffix string
		mult   int
	}{{"K", 1024}, {"M", 1024 * 1024}, {"G", 1024 * 1024 * 1024}} {
		if strings.HasSuffix(s, su.suffix) {
			mult = su.mult
			s = strings.TrimSuffix(s, su.suffix)
			break
		}
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, false
	}
	return n * mult, true
}

func fmtBytes(b int) string {
	if b <= 0 {
		return unknown
	}
	if b%(1<<20) == 0 {
		return fmt.Sprintf("%d MiB", b>>20)
	}
	if b >= 1<<20 {
		return fmt.Sprintf("%.2f MiB", float64(b)/float64(1<<20))
	}
	return fmt.Sprintf("%d KiB", b>>10)
}

func fmtFreq(kHz int) string {
	if kHz <= 0 {
		return unknown
	}
	if kHz >= 1000000 {
		return fmt.Sprintf("%.2f GHz", float64(kHz)/1000000.0)
	}
	return fmt.Sprintf("%d MHz", kHz)
}

func fmtInt(n int) string {
	if n < 0 {
		return unknown
	}
	return strconv.Itoa(n)
}

func fmtFLOP(v float64) string {
	if v <= 0 {
		return unknown
	}
	switch {
	case v >= 1e12:
		return fmt.Sprintf("%.2f TFLOP/s", v/1e12)
	case v >= 1e9:
		return fmt.Sprintf("%.2f GFLOP/s", v/1e9)
	default:
		return fmt.Sprintf("%.2f MFLOP/s", v/1e6)
	}
}

func numOrUnknown(n int) any {
	if n < 0 {
		return unknown
	}
	return n
}

func hasFlag(flags []string, name string) bool {
	for _, f := range flags {
		if f == name {
			return true
		}
	}
	return false
}

func firstValue(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(m[k]); v != "" {
			return v
		}
	}
	return ""
}

func cleanCPUName(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "(R)", "")
	s = strings.ReplaceAll(s, "(TM)", "")
	s = strings.ReplaceAll(s, "(C)", "")
	return strings.TrimSpace(s)
}

func vendorName(id string) string {
	switch id {
	case "GenuineIntel":
		return "Intel"
	case "AuthenticAMD":
		return "AMD"
	case "ARM", "Arm":
		return "ARM"
	default:
		if id == "" {
			return unknown
		}
		return id
	}
}

func armVendor(impl int) string {
	switch impl {
	case 0x41:
		return "ARM"
	case 0x51:
		return "Qualcomm"
	case 0x4e:
		return "NVIDIA"
	case 0x61:
		return "Apple"
	default:
		return unknown
	}
}

// parseCPUList expands a sysfs CPU list such as "0-1", "12-15", "0,3,8-9".
func parseCPUList(s string) []int {
	var out []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "-") {
			ab := strings.SplitN(part, "-", 2)
			a, e1 := strconv.Atoi(ab[0])
			b, e2 := strconv.Atoi(ab[1])
			if e1 != nil || e2 != nil || b < a {
				continue
			}
			for i := a; i <= b; i++ {
				out = append(out, i)
			}
		} else if n, err := strconv.Atoi(part); err == nil {
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}

func cpuListKey(s string) string {
	cpus := parseCPUList(s)
	parts := make([]string, len(cpus))
	for i, c := range cpus {
		parts[i] = strconv.Itoa(c)
	}
	return strings.Join(parts, ",")
}

// ---------------------------------------------------------------------------
// Data model
// ---------------------------------------------------------------------------

type cacheCombo struct {
	Size      int
	Instances int
}

type CacheInfo struct {
	Level  int
	Type   string
	Combos []cacheCombo
	Line   int
}

func cacheLabel(c CacheInfo) string {
	if c.Level == 1 {
		if c.Type == "Data" {
			return "L1d"
		}
		if c.Type == "Instruction" {
			return "L1i"
		}
	}
	return fmt.Sprintf("L%d", c.Level)
}

func fmtCombos(c CacheInfo) string {
	parts := make([]string, 0, len(c.Combos))
	for _, x := range c.Combos {
		parts = append(parts, fmt.Sprintf("%s ×%d", fmtBytes(x.Size), x.Instances))
	}
	return strings.Join(parts, ", ")
}

func cacheTotal(c CacheInfo) int {
	total := 0
	for _, x := range c.Combos {
		total += x.Size * x.Instances
	}
	return total
}

func typeRank(t string) int {
	switch t {
	case "Data":
		return 0
	case "Instruction":
		return 1
	case "Unified":
		return 2
	default:
		return 3
	}
}

type CoreGroup struct {
	Type       string // "P", "E" or ""
	Name       string
	Cores      int
	Threads    int
	MaxFreqkHz int
	FMAUnits   int
	Caches     []CacheInfo
}

type CPUInfo struct {
	Name    string
	Vendor  string
	Micro   string
	Process string

	Family, Model, Stepping int
	ARMImplementer          int
	ARMPart                 int
	ARMVariant              int
	ARMRevision             int

	Sockets int
	Cores   int
	Threads int
	Hybrid  bool

	Groups []CoreGroup
	Caches []CacheInfo

	SIMD     []string
	FMA      []string
	AllFlags []string

	PeakSP, PeakDP float64
	PeakOK         bool

	Arch    string
	Sources []string
	Notes   []string

	table *uarchEntry
}

type options struct {
	noColor     bool
	jsonOut     bool
	sysfsOnly   bool
	cpuinfoOnly bool
	verbose     bool
}

// ---------------------------------------------------------------------------
// /proc/cpuinfo
// ---------------------------------------------------------------------------

func parseCPUInfo() []map[string]string {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return nil
	}
	var blocks []map[string]string
	cur := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			if len(cur) > 0 {
				blocks = append(blocks, cur)
				cur = map[string]string{}
			}
			continue
		}
		kv := strings.SplitN(line, ":", 2)
		if len(kv) != 2 {
			continue
		}
		cur[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
	}
	if len(cur) > 0 {
		blocks = append(blocks, cur)
	}
	return blocks
}

func socketsFromCPUInfo(blocks []map[string]string) int {
	seen := map[string]bool{}
	for _, b := range blocks {
		if v := b["physical id"]; v != "" {
			seen[v] = true
		}
	}
	if len(seen) == 0 {
		return -1
	}
	return len(seen)
}

func coresFromCPUInfo(blocks []map[string]string) int {
	seen := map[string]bool{}
	for _, b := range blocks {
		p, c := b["physical id"], b["core id"]
		if p != "" && c != "" {
			seen[p+":"+c] = true
		}
	}
	if len(seen) == 0 {
		return -1
	}
	return len(seen)
}

// ---------------------------------------------------------------------------
// /sys/devices/system/cpu
// ---------------------------------------------------------------------------

func sysfsUsable() bool {
	_, err := os.Stat(sysCPUBase + "/present")
	return err == nil
}

func sysfsCPUs(blocks []map[string]string) []int {
	var cpus []int
	if s, ok := readTrim(sysCPUBase + "/present"); ok {
		cpus = parseCPUList(s)
	}
	if len(cpus) == 0 {
		if s, ok := readTrim(sysCPUBase + "/online"); ok {
			cpus = parseCPUList(s)
		}
	}
	if len(cpus) == 0 {
		for _, b := range blocks {
			if n, ok := b["processor"]; ok {
				cpus = append(cpus, atoi(n))
			}
		}
		sort.Ints(cpus)
	}
	return cpus
}

type sysTopo struct {
	pkg, core, die, cluster int
	threadSiblings          int
	coreSiblings            int
}

func readTopo(cpu int) sysTopo {
	t := sysTopo{pkg: -1, core: -1, die: -1, cluster: -1, threadSiblings: -1, coreSiblings: -1}
	base := fmt.Sprintf("%s/cpu%d/topology/", sysCPUBase, cpu)
	if v, ok := readInt(base + "physical_package_id"); ok {
		t.pkg = v
	}
	if v, ok := readInt(base + "core_id"); ok {
		t.core = v
	}
	if v, ok := readInt(base + "die_id"); ok {
		t.die = v
	}
	if v, ok := readInt(base + "cluster_id"); ok {
		t.cluster = v
	}
	if v, ok := readTrim(base + "thread_siblings"); ok {
		t.threadSiblings = parseHexField(v)
	}
	if v, ok := readTrim(base + "core_siblings"); ok {
		t.coreSiblings = parseHexField(v)
	}
	return t
}

func readMaxFreq(cpu int) (int, bool) {
	paths := []string{
		fmt.Sprintf("%s/cpu%d/cpufreq/cpuinfo_max_freq", sysCPUBase, cpu),
		fmt.Sprintf("%s/cpu%d/cpufreq/scaling_max_freq", sysCPUBase, cpu),
		fmt.Sprintf("%s/cpufreq/policy%d/cpuinfo_max_freq", sysCPUBase, cpu),
		fmt.Sprintf("%s/cpufreq/policy%d/scaling_max_freq", sysCPUBase, cpu),
	}
	for _, p := range paths {
		if v, ok := readInt(p); ok && v > 0 {
			return v, true
		}
	}
	return 0, false
}

type cacheInst struct {
	level, line, ways, sets int
	typ, shared             string
	size                    int
}

func collectSysCaches(cpus []int) []cacheInst {
	var insts []cacheInst
	for _, cpu := range cpus {
		for idx := 0; idx < 16; idx++ {
			base := fmt.Sprintf("%s/cpu%d/cache/index%d/", sysCPUBase, cpu, idx)
			level, ok1 := readInt(base + "level")
			typ, ok2 := readTrim(base + "type")
			sizeStr, ok3 := readTrim(base + "size")
			if !ok1 || !ok2 || !ok3 {
				continue
			}
			size, ok4 := parseSize(sizeStr)
			if !ok4 {
				continue
			}
			shared, _ := readTrim(base + "shared_cpu_list")
			line, _ := readInt(base + "coherency_line_size")
			ways, _ := readInt(base + "ways_of_associativity")
			sets, _ := readInt(base + "number_of_sets")
			insts = append(insts, cacheInst{
				level: level, typ: typ, size: size, shared: cpuListKey(shared),
				line: line, ways: ways, sets: sets,
			})
		}
	}
	return insts
}

// aggregateCaches deduplicates shared caches by their shared_cpu_list, so a
// cache shared by two SMT threads is counted once, and an L3 shared by all
// CPUs is counted once rather than once per CPU.
func aggregateCaches(insts []cacheInst) []CacheInfo {
	type aggKey struct {
		level int
		typ   string
	}
	seen := map[string]bool{}
	counts := map[aggKey]map[int]int{}
	lineOf := map[aggKey]int{}
	for _, c := range insts {
		key := fmt.Sprintf("%d|%s|%s", c.level, c.typ, c.shared)
		if seen[key] {
			continue
		}
		seen[key] = true
		ak := aggKey{c.level, c.typ}
		if counts[ak] == nil {
			counts[ak] = map[int]int{}
			lineOf[ak] = c.line
		}
		counts[ak][c.size]++
	}
	var out []CacheInfo
	for ak, sizes := range counts {
		c := CacheInfo{Level: ak.level, Type: ak.typ, Line: lineOf[ak]}
		for size, n := range sizes {
			c.Combos = append(c.Combos, cacheCombo{size, n})
		}
		sort.Slice(c.Combos, func(i, j int) bool { return c.Combos[i].Size > c.Combos[j].Size })
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Level != out[j].Level {
			return out[i].Level < out[j].Level
		}
		return typeRank(out[i].Type) < typeRank(out[j].Type)
	})
	return out
}

// ---------------------------------------------------------------------------
// Feature extraction
// ---------------------------------------------------------------------------

var simdFlags = []struct{ flag, label string }{
	{"mmx", "MMX"}, {"sse", "SSE"}, {"sse2", "SSE2"}, {"sse3", "SSE3"},
	{"pni", "SSE3"}, // Linux historically reports SSE3 as "pni"
	{"ssse3", "SSSE3"}, {"sse4_1", "SSE4.1"}, {"sse4_2", "SSE4.2"},
	{"sse4a", "SSE4a"}, {"avx", "AVX"}, {"avx2", "AVX2"},
	{"avx512f", "AVX-512"}, {"avx512vl", "AVX-512-VL"},
	{"avx512bw", "AVX-512-BW"}, {"avx512dq", "AVX-512-DQ"},
	{"avx_vnni", "AVX-VNNI"}, {"avx512_vnni", "AVX-512-VNNI"},
	{"pclmulqdq", "PCLMULQDQ"}, {"aes", "AES-NI"}, {"sha_ni", "SHA-NI"},
	{"sha", "SHA"}, {"sha1", "SHA1"}, {"sha2", "SHA2"}, {"sha3", "SHA3"},
	{"gfni", "GFNI"}, {"vaes", "VAES"}, {"vpclmulqdq", "VPCLMULQDQ"},
	{"bmi1", "BMI1"}, {"bmi2", "BMI2"}, {"f16c", "F16C"},
	{"movbe", "MOVBE"}, {"popcnt", "POPCNT"}, {"rdrand", "RDRAND"},
	{"rdseed", "RDSEED"}, {"adx", "ADX"}, {"xop", "XOP"}, {"abm", "ABM"},
	{"3dnow", "3DNow!"}, {"neon", "NEON"}, {"asimd", "ASIMD"},
	{"sve", "SVE"}, {"sve2", "SVE2"}, {"dotprod", "DOTPROD"},
	{"crc32", "CRC32"}, {"pmull", "PMULL"},
}

var primarySIMD = map[string]bool{
	"MMX": true, "SSE": true, "SSE2": true, "SSE3": true, "SSSE3": true,
	"SSE4.1": true, "SSE4.2": true, "AVX": true, "AVX2": true,
	"AVX-512": true, "NEON": true, "ASIMD": true, "SVE": true, "SVE2": true,
}

func extractFeatures(flags []string) (simd, fma []string) {
	seen := map[string]bool{}
	for _, e := range simdFlags {
		if hasFlag(flags, e.flag) && !seen[e.label] {
			seen[e.label] = true
			simd = append(simd, e.label)
		}
	}
	for _, e := range []struct{ flag, label string }{{"fma", "FMA3"}, {"fma4", "FMA4"}} {
		if hasFlag(flags, e.flag) {
			fma = append(fma, e.label)
		}
	}
	return simd, fma
}

func primaryFeatures(all []string) string {
	var keep []string
	for _, s := range all {
		if primarySIMD[s] {
			keep = append(keep, s)
		}
	}
	if len(keep) == 0 && len(all) > 0 {
		n := len(all)
		if n > 10 {
			n = 10
		}
		return strings.Join(all[:n], ", ")
	}
	return strings.Join(keep, ", ")
}

func simdLanes(inf CPUInfo) (int, bool) {
	if strings.HasPrefix(inf.Arch, "arm") {
		if hasFlag(inf.AllFlags, "sve") || hasFlag(inf.AllFlags, "sve2") {
			return 0, false // vector length is not exposed here
		}
		if hasFlag(inf.AllFlags, "neon") || hasFlag(inf.AllFlags, "asimd") {
			return 4, true
		}
		return 0, false
	}
	// Zen 4 implements AVX-512 as two 256-bit halves; keep the effective
	// 256-bit width rather than assuming a native 512-bit datapath.
	if inf.table != nil && inf.table.uarch == "Zen 4" {
		return 8, true
	}
	switch {
	case hasFlag(inf.AllFlags, "avx512f"):
		return 16, true
	case hasFlag(inf.AllFlags, "avx2"), hasFlag(inf.AllFlags, "avx"):
		return 8, true
	case hasFlag(inf.AllFlags, "sse4_2"), hasFlag(inf.AllFlags, "sse4_1"),
		hasFlag(inf.AllFlags, "ssse3"), hasFlag(inf.AllFlags, "sse2"),
		hasFlag(inf.AllFlags, "sse"):
		return 4, true
	}
	return 0, false
}

func computePeak(inf CPUInfo) (float64, float64, bool) {
	lanes, ok := simdLanes(inf)
	if !ok || len(inf.Groups) == 0 {
		return 0, 0, false
	}
	ops := 1
	if hasFlag(inf.AllFlags, "fma") || hasFlag(inf.AllFlags, "fma4") {
		ops = 2
	}
	var sp, dp float64
	for _, g := range inf.Groups {
		if g.Cores <= 0 || g.MaxFreqkHz <= 0 {
			return 0, 0, false
		}
		units := g.FMAUnits
		if units <= 0 {
			units = 1
		}
		hz := float64(g.MaxFreqkHz) * 1000.0
		sp += float64(g.Cores) * hz * float64(lanes*ops*units)
		dp += float64(g.Cores) * hz * float64((lanes/2)*ops*units)
	}
	if sp <= 0 {
		return 0, 0, false
	}
	return sp, dp, true
}

// ---------------------------------------------------------------------------
// Assembly of the final info structure
// ---------------------------------------------------------------------------

func makeGroup(kind string, cpus []int, topo map[int]sysTopo, freqs map[int]int, table *uarchEntry) CoreGroup {
	g := CoreGroup{Type: kind, FMAUnits: 1, MaxFreqkHz: -1}
	if kind == "P" {
		g.Name = "P-Core"
	} else if kind == "E" {
		g.Name = "E-Core"
	}
	if table != nil {
		if kind == "P" && table.pName != "" {
			g.Name = table.pName
		}
		if kind == "E" && table.eName != "" {
			g.Name = table.eName
		}
		if kind == "P" && table.pFMA > 0 {
			g.FMAUnits = table.pFMA
		}
		if kind == "E" && table.eFMA > 0 {
			g.FMAUnits = table.eFMA
		}
	}
	g.Threads = len(cpus)
	keys := map[string]bool{}
	var insts []cacheInst
	for _, c := range cpus {
		t := topo[c]
		keys[fmt.Sprintf("%d:%d", t.pkg, t.core)] = true
		if f, ok := freqs[c]; ok && f > g.MaxFreqkHz {
			g.MaxFreqkHz = f
		}
		insts = append(insts, collectSysCaches([]int{c})...)
	}
	g.Cores = len(keys)
	g.Caches = aggregateCaches(insts)
	return g
}

func buildInfo(o options) CPUInfo {
	inf := CPUInfo{Arch: runtime.GOARCH, Sources: []string{"/proc/cpuinfo"}}
	blocks := parseCPUInfo()
	if len(blocks) == 0 {
		inf.Notes = append(inf.Notes, "/proc/cpuinfo could not be read")
	}
	first := map[string]string{}
	if len(blocks) > 0 {
		first = blocks[0]
	}

	isARM := strings.HasPrefix(inf.Arch, "arm") || inf.Arch == "aarch64"
	if isARM {
		inf.Name = firstValue(first, "model name", "Hardware", "Processor")
		inf.ARMImplementer = parseHexField(first["CPU implementer"])
		inf.ARMPart = parseHexField(first["CPU part"])
		inf.ARMVariant = parseHexField(first["CPU variant"])
		inf.ARMRevision = parseHexField(first["CPU revision"])
		inf.Vendor = armVendor(inf.ARMImplementer)
		inf.Micro = lookupARM(inf.ARMImplementer, inf.ARMPart)
		inf.Process = unknown
		inf.AllFlags = strings.Fields(first["Features"])
	} else {
		rawVendor := first["vendor_id"]
		inf.Vendor = vendorName(rawVendor)
		inf.Name = cleanCPUName(firstValue(first, "model name", "model"))
		inf.Family = atoi(first["cpu family"])
		inf.Model = atoi(first["model"])
		inf.Stepping = atoi(first["stepping"])
		inf.AllFlags = strings.Fields(first["flags"])
		if e := lookupUarch(rawVendor, inf.Family, inf.Model); e != nil {
			inf.table = e
			inf.Micro = e.uarch
			inf.Process = e.process
		}
	}
	if inf.Name == "" {
		inf.Name = unknown
	}
	if inf.Vendor == "" {
		inf.Vendor = unknown
	}
	if inf.Micro == "" {
		inf.Micro = unknown
	}
	if inf.Process == "" {
		inf.Process = unknown
	}

	useSys := sysfsUsable()
	if o.cpuinfoOnly {
		useSys = false
		inf.Notes = append(inf.Notes, "--cpuinfo: /sys topology and cpufreq ignored")
	} else if o.sysfsOnly {
		if !useSys {
			inf.Notes = append(inf.Notes, "--sysfs requested but sysfs is unavailable")
		}
	}

	var cpus []int
	var topo map[int]sysTopo
	var freqs map[int]int

	if useSys {
		cpus = sysfsCPUs(blocks)
		if len(cpus) == 0 {
			useSys = false
		} else {
			inf.Sources = append(inf.Sources, sysCPUBase)
			topo = map[int]sysTopo{}
			freqs = map[int]int{}
			pkgs := map[int]bool{}
			coreKeys := map[string]bool{}
			for _, c := range cpus {
				t := readTopo(c)
				topo[c] = t
				if t.pkg >= 0 {
					pkgs[t.pkg] = true
				}
				if t.core >= 0 {
					coreKeys[fmt.Sprintf("%d:%d", t.pkg, t.core)] = true
				}
				if f, ok := readMaxFreq(c); ok {
					freqs[c] = f
				}
			}
			if len(pkgs) > 0 {
				inf.Sockets = len(pkgs)
			} else {
				inf.Sockets = socketsFromCPUInfo(blocks)
			}
			if len(coreKeys) > 0 {
				inf.Cores = len(coreKeys)
			} else {
				inf.Cores = coresFromCPUInfo(blocks)
			}
			inf.Threads = len(cpus)
			inf.Caches = aggregateCaches(collectSysCaches(cpus))
		}
	}

	if !useSys {
		inf.Threads = len(blocks)
		inf.Sockets = socketsFromCPUInfo(blocks)
		inf.Cores = coresFromCPUInfo(blocks)
		if cs := firstValue(first, "cache size"); cs != "" {
			if b, ok := parseSize(cs); ok {
				inf.Caches = []CacheInfo{{Level: 3, Type: "Unified", Combos: []cacheCombo{{b, 1}}}}
				inf.Notes = append(inf.Notes, "cache size from /proc/cpuinfo is the last-level cache")
			}
		}
	}

	hybrid := hasFlag(inf.AllFlags, "hybrid") || (inf.table != nil && inf.table.hybrid)
	inf.Hybrid = hybrid
	if hybrid && useSys {
		var pcpus, ecpus []int
		for _, c := range cpus {
			t := topo[c]
			// P-cores are SMT-capable (more than one thread sibling);
			// E-cores expose a single sibling on current hybrid parts.
			if bits.OnesCount(uint(t.threadSiblings)) > 1 {
				pcpus = append(pcpus, c)
			} else {
				ecpus = append(ecpus, c)
			}
		}
		inf.Notes = append(inf.Notes, "P/E split from SMT sibling count in /sys topology")
		if len(pcpus) > 0 {
			inf.Groups = append(inf.Groups, makeGroup("P", pcpus, topo, freqs, inf.table))
		}
		if len(ecpus) > 0 {
			inf.Groups = append(inf.Groups, makeGroup("E", ecpus, topo, freqs, inf.table))
		}
		if len(inf.Groups) == 0 {
			inf.Notes = append(inf.Notes, "hybrid CPU detected but core-type split could not be resolved")
			inf.Hybrid = false
		}
	} else if hybrid {
		inf.Notes = append(inf.Notes, "hybrid CPU detected; core-type split needs /sys topology")
	}

	if len(inf.Groups) == 0 {
		maxkHz := -1
		for _, f := range freqs {
			if f > maxkHz {
				maxkHz = f
			}
		}
		g := CoreGroup{Type: "", Name: inf.Micro, Cores: inf.Cores, Threads: inf.Threads,
			MaxFreqkHz: maxkHz, FMAUnits: 1, Caches: inf.Caches}
		if inf.table != nil && inf.table.pFMA > 0 {
			g.FMAUnits = inf.table.pFMA
		}
		inf.Groups = []CoreGroup{g}
	}

	inf.SIMD, inf.FMA = extractFeatures(inf.AllFlags)

	sp, dp, ok := computePeak(inf)
	inf.PeakSP, inf.PeakDP, inf.PeakOK = sp, dp, ok

	return inf
}

// ---------------------------------------------------------------------------
// Color handling and terminal width
// ---------------------------------------------------------------------------

type colorMode int

const (
	colorNone colorMode = iota
	color256
	colorTrue
)

type colorKey int

const (
	cBrand colorKey = iota
	cLabel
	cValue
	cAccent
	cDim
	cSection
	cWarn
)

var trueColors = [][3]int{
	{0, 210, 255},   // brand
	{94, 156, 255},  // label
	{232, 238, 245}, // value
	{205, 133, 255}, // accent
	{120, 140, 160}, // dim
	{90, 220, 190},  // section
	{255, 185, 95},  // warn
}

var colors256 = []int{51, 111, 255, 141, 245, 78, 215}

func stdoutIsTTY() bool {
	var ws winsize
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdout.Fd(), uintptr(tiocgwinsz), uintptr(unsafe.Pointer(&ws)))
	return errno == 0
}

func detectColorMode(noColor bool) colorMode {
	if noColor {
		return colorNone
	}
	// Never emit color into a pipe, file or CI log by default.
	if !stdoutIsTTY() {
		return colorNone
	}
	if v, ok := os.LookupEnv("NO_COLOR"); ok && v != "" {
		return colorNone
	}
	ct := os.Getenv("COLORTERM")
	if strings.Contains(ct, "truecolor") || strings.Contains(ct, "24bit") {
		return colorTrue
	}
	if strings.Contains(os.Getenv("TERM"), "256color") {
		return color256
	}
	return colorNone
}

func colorize(s string, k colorKey, m colorMode) string {
	if s == "" || m == colorNone {
		return s
	}
	var code string
	switch m {
	case colorTrue:
		c := trueColors[k]
		code = fmt.Sprintf("\x1b[38;2;%d;%d;%dm", c[0], c[1], c[2])
	case color256:
		code = fmt.Sprintf("\x1b[38;5;%dm", colors256[k])
	}
	return code + s + "\x1b[0m"
}

func isWide(r rune) bool {
	return (r >= 0x1100 && r <= 0x115f) ||
		(r >= 0x2e80 && r <= 0xa4cf) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x1f300 && r <= 0x1faff)
}

func visibleWidth(s string) int {
	w := 0
	esc := false
	for _, r := range s {
		if r == 0x1b {
			esc = true
			continue
		}
		if esc {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				esc = false
			}
			continue
		}
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || r == '\r' || r == '\n' {
			continue
		}
		if isWide(r) {
			w += 2
		} else {
			w++
		}
	}
	return w
}

func padRight(s string, width int) string {
	w := visibleWidth(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

type winsize struct{ Row, Col, Xpixel, Ypixel uint16 }

func terminalSize() (int, int) {
	var ws winsize
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdout.Fd(), uintptr(tiocgwinsz), uintptr(unsafe.Pointer(&ws)))
	cols := 80
	rows := 24
	if errno == 0 {
		if ws.Col > 0 {
			cols = int(ws.Col)
		}
		if ws.Row > 0 {
			rows = int(ws.Row)
		}
	}
	if s := os.Getenv("COLUMNS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			cols = n
		}
	}
	return cols, rows
}

// ---------------------------------------------------------------------------
// Original art (abstract patterns; not copies of any official logo)
// ---------------------------------------------------------------------------

type asciiArt struct{ lines []string }

func artFor(vendor, arch string) asciiArt {
	var lines []string
	switch {
	case vendor == "Intel":
		lines = []string{
			"      ▄▄▄▄▄▄▄▄▄",
			"    ▄█▀▀▀▀▀▀▀▀▀█▄",
			"   █▀ ▒▒▒▒▒▒▒▒▒ ▀█",
			"  █  ▒▓▓▓▓▓▓▓▓▓▒  █",
			"  █  ▒▓▓███████▓▓▒  █",
			"  █  ▒▓▓█░░░░░█▓▓▒  █",
			"  █  ▒▓▓███████▓▓▒  █",
			"  █  ▒▓▓▓▓▓▓▓▓▓▓▒  █",
			"   █▄ ▒▒▒▒▒▒▒▒▒ ▄█",
			"    ▀█▄▄▄▄▄▄▄▄▄█▀",
			"      ▀▀▀▀▀▀▀▀▀",
		}
	case vendor == "AMD":
		lines = []string{
			"        ▄█▄",
			"       █████",
			"      ███████",
			"     ███▀▀▀███",
			"    ███▀▓▓▓▀███",
			"   ███▀▓███▓▀███",
			"  ███▀▓█████▓▀███",
			" ███▀▓▓▓▓▓▓▓▀███",
			"███▀           ▀███",
		}
	case vendor == "ARM" || strings.HasPrefix(arch, "arm") || arch == "aarch64":
		lines = []string{
			"  ▄█▄   ▄█▄   ▄█▄",
			" █████████████████",
			"  ▀█▀   ▀█▀   ▀█▀",
			"  ▄█▄   ▄█▄   ▄█▄",
			" █████████████████",
			"  ▀█▀   ▀█▀   ▀█▀",
			"  ▄█▄   ▄█▄   ▄█▄",
			" █████████████████",
			"  ▀█▀   ▀█▀   ▀█▀",
		}
	default:
		lines = []string{
			"  ┌───────────────┐",
			"  │░░░░░░░░░░░░░░░│",
			"  │░▒▒▒▒▒▒▒▒▒▒▒▒▒░│",
			"  │░▒▓▓▓▓▓▓▓▓▓▓▓▒░│",
			"  │░▒▓█████████▓▒░│",
			"  │░▒▓█████████▓▒░│",
			"  │░▒▓▓▓▓▓▓▓▓▓▓▓▒░│",
			"  │░▒▒▒▒▒▒▒▒▒▒▒▒▒░│",
			"  │░░░░░░░░░░░░░░░│",
			"  └───────────────┘",
		}
	}
	// Center each row so small differences in glyph width do not skew the art.
	max := 0
	for _, l := range lines {
		if w := visibleWidth(l); w > max {
			max = w
		}
	}
	for i, l := range lines {
		pad := max - visibleWidth(l)
		left := pad / 2
		lines[i] = strings.Repeat(" ", left) + l + strings.Repeat(" ", pad-left)
	}
	// A short caption makes every vendor block the same visual height.
	lines = append(lines, "", "   ◤ "+toolName+" "+toolVersion+" ◢")
	return asciiArt{lines: lines}
}

func colorArt(a asciiArt, m colorMode) []string {
	keys := []colorKey{cBrand, cBrand, cLabel, cLabel, cAccent, cAccent, cLabel, cLabel, cBrand, cBrand, cBrand, cBrand, cDim}
	out := make([]string, len(a.lines))
	for i, l := range a.lines {
		out[i] = colorize(l, keys[i%len(keys)], m)
	}
	return out
}

// ---------------------------------------------------------------------------
// Text rendering
// ---------------------------------------------------------------------------

type infoLine struct {
	label, value string
	kind         int // 0 = normal, 1 = section, 2 = blank
}

func buildInfoLines(inf CPUInfo) []infoLine {
	var out []infoLine
	add := func(l, v string) { out = append(out, infoLine{label: l, value: v}) }
	section := func(s string) { out = append(out, infoLine{label: s, kind: 1}) }

	section("CPU")
	add("Name", inf.Name)
	add("Vendor", inf.Vendor)
	add("Microarchitecture", inf.Micro)
	add("Process node", inf.Process)
	if !strings.HasPrefix(inf.Arch, "arm") && inf.Arch != "aarch64" {
		add("Family/Model/Step", fmt.Sprintf("%s / %s / %s",
			fmtInt(inf.Family), fmtInt(inf.Model), fmtInt(inf.Stepping)))
	} else {
		add("Part", fmt.Sprintf("impl 0x%02x / part 0x%03x", inf.ARMImplementer, inf.ARMPart))
	}

	out = append(out, infoLine{kind: 2})
	section("Topology")
	add("Sockets", fmtInt(inf.Sockets))
	add("Cores", fmtInt(inf.Cores))
	add("Threads", fmtInt(inf.Threads))
	for _, g := range inf.Groups {
		if g.Type == "" {
			add("Max frequency", fmtFreq(g.MaxFreqkHz))
		} else {
			label := g.Name
			if label == "" {
				label = g.Type + "-Core"
			}
			add(label, fmt.Sprintf("%s cores / %s threads, up to %s",
				fmtInt(g.Cores), fmtInt(g.Threads), fmtFreq(g.MaxFreqkHz)))
		}
	}

	out = append(out, infoLine{kind: 2})
	section("Caches")
	for _, c := range inf.Caches {
		add(cacheLabel(c), fmtCombos(c))
	}
	if len(inf.Caches) == 0 {
		add("L1/L2/L3", unknown)
	}
	if inf.Hybrid {
		for _, g := range inf.Groups {
			if g.Type == "" {
				continue
			}
			label := g.Name
			if label == "" {
				label = g.Type + "-Core"
			}
			out = append(out, infoLine{kind: 2})
			section(label + " caches")
			for _, c := range g.Caches {
				s := fmtCombos(c)
				if c.Level >= 3 {
					s += " (shared)"
				}
				add(cacheLabel(c), s)
			}
			if len(g.Caches) == 0 {
				add("L1/L2/L3", unknown)
			}
		}
	}

	out = append(out, infoLine{kind: 2})
	section("Features")
	add("SIMD", primaryFeatures(inf.SIMD))
	fma := strings.Join(inf.FMA, ", ")
	if fma == "" {
		fma = unknown
	}
	add("FMA", fma)

	out = append(out, infoLine{kind: 2})
	section("Performance")
	if inf.PeakOK {
		add("Peak FP32", fmtFLOP(inf.PeakSP)+" (theoretical)")
		add("Peak FP64", fmtFLOP(inf.PeakDP)+" (theoretical)")
	} else {
		add("Peak FP32", unknown)
		add("Peak FP64", unknown)
	}
	return out
}

func formatInfoLines(lines []infoLine, m colorMode) []string {
	lw := 0
	for _, l := range lines {
		if l.kind == 0 && len(l.label) > lw {
			lw = len(l.label)
		}
	}
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		switch l.kind {
		case 1:
			bar := "── " + l.label + " "
			target := lw + 2 + 40
			if w := visibleWidth(bar); w < target {
				bar += strings.Repeat("─", target-w)
			}
			out = append(out, colorize(bar, cSection, m))
		case 2:
			out = append(out, "")
		default:
			out = append(out, colorize(padRight(l.label, lw), cLabel, m)+": "+
				colorize(l.value, cValue, m))
		}
	}
	return out
}

func renderColumns(art, info []string, termWidth int) {
	aw := 0
	for _, l := range art {
		if w := visibleWidth(l); w > aw {
			aw = w
		}
	}
	iw := 0
	for _, l := range info {
		if w := visibleWidth(l); w > iw {
			iw = w
		}
	}
	if termWidth <= 0 || aw+3+iw > termWidth {
		for _, l := range art {
			fmt.Println(l)
		}
		fmt.Println()
		for _, l := range info {
			fmt.Println(l)
		}
		return
	}
	n := len(art)
	if len(info) > n {
		n = len(info)
	}
	for i := 0; i < n; i++ {
		var a, s string
		if i < len(art) {
			a = art[i]
		}
		if i < len(info) {
			s = info[i]
		}
		fmt.Println(padRight(a, aw) + "  " + s)
	}
}

func renderVerbose(inf CPUInfo) {
	fmt.Println("── verbose ─────────────────────────────")
	fmt.Println("tool:        " + toolName + " " + toolVersion)
	fmt.Println("arch:        " + inf.Arch)
	fmt.Println("sources:     " + strings.Join(inf.Sources, ", "))
	if !strings.HasPrefix(inf.Arch, "arm") && inf.Arch != "aarch64" {
		fmt.Printf("raw:         family=%d (0x%x) model=%d (0x%x) stepping=%d\n",
			inf.Family, inf.Family, inf.Model, inf.Model, inf.Stepping)
	} else {
		fmt.Printf("raw:         implementer=0x%02x variant=0x%x part=0x%03x revision=%d\n",
			inf.ARMImplementer, inf.ARMVariant, inf.ARMPart, inf.ARMRevision)
	}
	fmt.Printf("hybrid:      %v\n", inf.Hybrid)
	for _, g := range inf.Groups {
		fmt.Printf("group:       %s cores=%d threads=%d max=%s fma_units=%d\n",
			g.Name+" ("+g.Type+")", g.Cores, g.Threads, fmtFreq(g.MaxFreqkHz), g.FMAUnits)
		for _, c := range g.Caches {
			fmt.Printf("  cache:     %s %s line=%dB\n", cacheLabel(c), fmtCombos(c), c.Line)
		}
	}
	fmt.Println("caches:      deduplicated by shared_cpu_list")
	for _, c := range inf.Caches {
		fmt.Printf("  %-5s %s total=%s\n", cacheLabel(c), fmtCombos(c), fmtBytes(cacheTotal(c)))
	}
	if inf.PeakOK {
		lanes, _ := simdLanes(inf)
		ops := 1
		if hasFlag(inf.AllFlags, "fma") || hasFlag(inf.AllFlags, "fma4") {
			ops = 2
		}
		fmt.Printf("peak model:  lanes=%d ops/lane=%d => FP32=%s FP64=%s\n",
			lanes, ops, fmtFLOP(inf.PeakSP), fmtFLOP(inf.PeakDP))
	} else {
		fmt.Println("peak model:  unknown (missing frequency or vector width)")
	}
	fmt.Println("all flags:   " + strings.Join(inf.AllFlags, " "))
	fmt.Println("simd:        " + strings.Join(inf.SIMD, ", "))
	fmt.Println("fma:         " + strings.Join(inf.FMA, ", "))
	for _, n := range inf.Notes {
		fmt.Println("note:        " + n)
	}
}

// ---------------------------------------------------------------------------
// JSON rendering
// ---------------------------------------------------------------------------

type jsonCache struct {
	Level       int    `json:"level"`
	Type        string `json:"type"`
	Label       string `json:"label"`
	PerInstance string `json:"per_instance"`
	Instances   any    `json:"instances"`
	Total       string `json:"total"`
}

type jsonGroup struct {
	Type     string      `json:"type"`
	Name     string      `json:"name"`
	Cores    any         `json:"cores"`
	Threads  any         `json:"threads"`
	MaxFreq  string      `json:"max_frequency"`
	Caches   []jsonCache `json:"caches"`
	FMAUnits any         `json:"fma_units"`
}

type jsonOut struct {
	Tool              string      `json:"tool"`
	Version           string      `json:"version"`
	Name              any         `json:"name"`
	Vendor            any         `json:"vendor"`
	Microarchitecture any         `json:"microarchitecture"`
	ProcessNode       any         `json:"process_node"`
	Family            any         `json:"family"`
	Model             any         `json:"model"`
	Stepping          any         `json:"stepping"`
	Sockets           any         `json:"sockets"`
	Cores             any         `json:"cores"`
	Threads           any         `json:"threads"`
	Hybrid            bool        `json:"hybrid"`
	CoreGroups        []jsonGroup `json:"core_groups"`
	Caches            []jsonCache `json:"caches"`
	SIMD              []string    `json:"simd"`
	FMA               []string    `json:"fma"`
	PeakFP32          string      `json:"peak_fp32"`
	PeakFP64          string      `json:"peak_fp64"`
	Sources           []string    `json:"sources"`
}

func jsonCaches(cs []CacheInfo) []jsonCache {
	out := make([]jsonCache, 0, len(cs))
	for _, c := range cs {
		per := make([]string, 0, len(c.Combos))
		total := 0
		for _, x := range c.Combos {
			per = append(per, fmt.Sprintf("%s ×%d", fmtBytes(x.Size), x.Instances))
			total += x.Size * x.Instances
		}
		inst := 0
		for _, x := range c.Combos {
			inst += x.Instances
		}
		out = append(out, jsonCache{
			Level: c.Level, Type: c.Type, Label: cacheLabel(c),
			PerInstance: strings.Join(per, ", "), Instances: inst, Total: fmtBytes(total),
		})
	}
	return out
}

func renderJSON(inf CPUInfo) {
	j := jsonOut{
		Tool: toolName, Version: toolVersion,
		Name: inf.Name, Vendor: inf.Vendor,
		Microarchitecture: inf.Micro, ProcessNode: inf.Process,
		Family: numOrUnknown(inf.Family), Model: numOrUnknown(inf.Model),
		Stepping: numOrUnknown(inf.Stepping),
		Sockets:  numOrUnknown(inf.Sockets), Cores: numOrUnknown(inf.Cores),
		Threads: numOrUnknown(inf.Threads), Hybrid: inf.Hybrid,
		Caches: jsonCaches(inf.Caches),
		SIMD:   inf.SIMD, FMA: inf.FMA,
		PeakFP32: unknown, PeakFP64: unknown,
		Sources: inf.Sources,
	}
	if inf.PeakOK {
		j.PeakFP32 = fmtFLOP(inf.PeakSP)
		j.PeakFP64 = fmtFLOP(inf.PeakDP)
	}
	for _, g := range inf.Groups {
		jg := jsonGroup{
			Type: g.Type, Name: g.Name,
			Cores: numOrUnknown(g.Cores), Threads: numOrUnknown(g.Threads),
			MaxFreq: fmtFreq(g.MaxFreqkHz), FMAUnits: numOrUnknown(g.FMAUnits),
			Caches: jsonCaches(g.Caches),
		}
		j.CoreGroups = append(j.CoreGroups, jg)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(j); err != nil {
		fmt.Fprintln(os.Stderr, "json error:", err)
		os.Exit(1)
	}
	fmt.Print(buf.String())
}

// ---------------------------------------------------------------------------
// Main
// ---------------------------------------------------------------------------

func usage() {
	fmt.Fprintf(os.Stderr, "%s %s - CPU information with original art\n\n", toolName, toolVersion)
	fmt.Fprintf(os.Stderr, "Usage: %s [options]\n\n", toolName)
	fmt.Fprintf(os.Stderr, "Options:\n")
	fmt.Fprintf(os.Stderr, "  --no-color   disable ANSI colors\n")
	fmt.Fprintf(os.Stderr, "  --json       emit structured JSON (no art, no colors)\n")
	fmt.Fprintf(os.Stderr, "  --sysfs      prefer /sys/devices/system/cpu\n")
	fmt.Fprintf(os.Stderr, "  --cpuinfo    prefer /proc/cpuinfo\n")
	fmt.Fprintf(os.Stderr, "  --verbose    show detection details and raw values\n")
	fmt.Fprintf(os.Stderr, "  -h, --help   show this help\n")
}

func main() {
	var o options
	flag.BoolVar(&o.noColor, "no-color", false, "disable ANSI colors")
	flag.BoolVar(&o.jsonOut, "json", false, "emit JSON")
	flag.BoolVar(&o.sysfsOnly, "sysfs", false, "prefer sysfs")
	flag.BoolVar(&o.cpuinfoOnly, "cpuinfo", false, "prefer /proc/cpuinfo")
	flag.BoolVar(&o.verbose, "verbose", false, "show detection details")
	flag.Usage = usage
	flag.Parse()

	if flag.NArg() > 0 {
		fmt.Fprintln(os.Stderr, toolName+": unexpected arguments:", strings.Join(flag.Args(), " "))
		usage()
		os.Exit(2)
	}
	if o.sysfsOnly && o.cpuinfoOnly {
		fmt.Fprintln(os.Stderr, toolName+": --sysfs and --cpuinfo are mutually exclusive")
		os.Exit(2)
	}

	inf := buildInfo(o)
	if o.jsonOut {
		renderJSON(inf)
		return
	}

	mode := detectColorMode(o.noColor)
	cols, _ := terminalSize()

	fmt.Println(colorize(toolName+" "+toolVersion, cBrand, mode) +
		colorize(" — CPU overview", cDim, mode))
	wide := 63
	if cols < wide {
		wide = cols
	}
	if wide > 0 {
		fmt.Println(colorize(strings.Repeat("═", wide), cDim, mode))
	}

	art := colorArt(artFor(inf.Vendor, inf.Arch), mode)
	info := formatInfoLines(buildInfoLines(inf), mode)
	renderColumns(art, info, cols)

	if o.verbose {
		renderVerbose(inf)
	}
}
