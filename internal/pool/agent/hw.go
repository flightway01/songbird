package agent

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Hardware is what the agent can learn about its machine.
type Hardware struct {
	OS, Arch, CPU, Accelerator string
	Cores                      int
	MemoryBytes                int64
}

func run(name string, args ...string) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return nil
	}
	return out
}

// DetectHardware reads CPU, memory and accelerator where it can. Missing
// pieces stay empty.
func DetectHardware() Hardware {
	h := Hardware{OS: runtime.GOOS, Arch: runtime.GOARCH, Cores: runtime.NumCPU()}
	switch runtime.GOOS {
	case "darwin":
		h.CPU = strings.TrimSpace(string(run("sysctl", "-n", "machdep.cpu.brand_string")))
		h.MemoryBytes, _ = strconv.ParseInt(strings.TrimSpace(string(run("sysctl", "-n", "hw.memsize"))), 10, 64)
		if runtime.GOARCH == "arm64" {
			h.Accelerator = "integrated GPU, unified memory (Metal)"
		}
	case "linux":
		h.MemoryBytes = meminfo("MemTotal")
		if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
					h.CPU = strings.TrimSpace(v)
					break
				}
			}
		}
		if _, err := exec.LookPath("nvidia-smi"); err == nil {
			out := run("nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader")
			h.Accelerator = strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
		}
	}
	return h
}

func meminfo(key string) int64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) >= 2 && strings.TrimSuffix(fields[0], ":") == key {
			kb, _ := strconv.ParseInt(fields[1], 10, 64)
			return kb << 10
		}
	}
	return 0
}

var vmStatRe = regexp.MustCompile(`^(Pages free|Pages inactive|Pages speculative|Pages purgeable):\s+(\d+)`)

// FreeMemory is memory available for new work: on macOS free, inactive,
// speculative and purgeable pages; on Linux MemAvailable.
func FreeMemory() int64 {
	switch runtime.GOOS {
	case "linux":
		return meminfo("MemAvailable")
	case "darwin":
		out := run("vm_stat")
		page := int64(16384)
		if i := bytes.Index(out, []byte("page size of ")); i >= 0 {
			rest := out[i+len("page size of "):]
			if j := bytes.IndexByte(rest, ' '); j > 0 {
				if v, err := strconv.ParseInt(string(rest[:j]), 10, 64); err == nil {
					page = v
				}
			}
		}
		var pages int64
		for _, line := range strings.Split(string(out), "\n") {
			if m := vmStatRe.FindStringSubmatch(line); m != nil {
				v, _ := strconv.ParseInt(m[2], 10, 64)
				pages += v
			}
		}
		return pages * page
	}
	return 0
}

// Presence is whether a person is using the machine.
type Presence struct {
	IdleSeconds float64 // -1 when unknown
	OnBattery   bool
}

// PresenceFunc reads presence. The real one works on macOS; elsewhere idle
// time is unknown and power is assumed mains.
type PresenceFunc func() Presence

var hidIdleRe = regexp.MustCompile(`"HIDIdleTime" = (\d+)`)

// SystemPresence reads input idle time and power source on macOS.
func SystemPresence() Presence {
	p := Presence{IdleSeconds: -1}
	if runtime.GOOS != "darwin" {
		return p
	}
	if m := hidIdleRe.FindSubmatch(run("ioreg", "-c", "IOHIDSystem", "-d", "4")); m != nil {
		if ns, err := strconv.ParseInt(string(m[1]), 10, 64); err == nil {
			p.IdleSeconds = float64(ns) / 1e9
		}
	}
	p.OnBattery = bytes.Contains(run("pmset", "-g", "batt"), []byte("'Battery Power'"))
	return p
}

// FilePresence is a test-only override of the idle signal: the file holds
// "active" (a person is using the machine), "idle", or "battery" (idle but
// on battery). A missing file means idle on mains. Used by demonstrations
// and tests; never needed in production.
func FilePresence(path string) PresenceFunc {
	return func() Presence {
		data, _ := os.ReadFile(path)
		switch strings.TrimSpace(string(data)) {
		case "active":
			return Presence{IdleSeconds: 0}
		case "battery":
			return Presence{IdleSeconds: 1e6, OnBattery: true}
		}
		return Presence{IdleSeconds: 1e6}
	}
}
