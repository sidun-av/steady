package collect

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// local reads this machine from /proc and /sys. In a container the machine's
// root is mounted somewhere (HOST_ROOT, /host by default).
type local struct{ root string }

func newLocal() *local {
	r := os.Getenv("HOST_ROOT")
	if r == "" {
		if _, err := os.Stat("/host/proc/stat"); err == nil {
			r = "/host"
		} else {
			r = "/"
		}
	}
	return &local{r}
}

func (h *local) file(p string) string {
	b, _ := os.ReadFile(filepath.Join(h.root, p))
	return string(b)
}

func num(s string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v
}

func (h *local) read(context.Context) (*reading, error) {
	r := &reading{at: time.Now(), net: map[string][2]float64{}}
	for _, line := range strings.Split(h.file("proc/stat"), "\n") {
		f := strings.Fields(line)
		if len(f) >= 5 && f[0] == "cpu" {
			// guest time is part of user time already
			for i, v := range f[1:min(len(f), 9)] {
				r.total += num(v)
				if i == 3 {
					r.idle = num(v)
				}
			}
		}
		if len(f) == 2 && f[0] == "btime" {
			r.boot = num(f[1])
		}
	}
	for _, line := range strings.Split(h.file("proc/meminfo"), "\n") {
		if f := strings.Fields(line); len(f) >= 2 {
			switch f[0] {
			case "MemTotal:":
				r.memTotal = num(f[1]) * 1024
			case "MemAvailable:":
				r.memAvail = num(f[1]) * 1024
			}
		}
	}
	if r.total == 0 || r.memTotal == 0 {
		return nil, fmt.Errorf("no /proc under %s: mount the machine's root there (see README)", h.root)
	}
	if f := strings.Fields(h.file("proc/loadavg")); len(f) > 0 {
		r.load = num(f[0])
	}
	// process 1 sees the machine's interfaces, this one only its container's
	dev := h.file("proc/1/net/dev")
	if dev == "" {
		dev = h.file("proc/net/dev")
	}
	for _, line := range strings.Split(dev, "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if f := strings.Fields(rest); ok && len(f) >= 9 {
			r.net[strings.TrimSpace(name)] = [2]float64{num(f[0]), num(f[8])}
		}
	}
	inputs, _ := filepath.Glob(filepath.Join(h.root, "sys/class/hwmon/hwmon*/temp*_input"))
	for _, p := range inputs {
		b, err := os.ReadFile(p)
		n, _ := os.ReadFile(filepath.Join(filepath.Dir(p), "name"))
		if err == nil {
			r.temps = append(r.temps, temp{strings.TrimSpace(string(n)), num(string(b)) / 1000})
		}
	}
	mounts := h.file("proc/1/mounts")
	if mounts == "" {
		mounts = h.file("proc/mounts")
	}
	for _, line := range strings.Split(mounts, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || !realFS[f[2]] {
			continue
		}
		m := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, `\`).Replace(f[1])
		var st syscall.Statfs_t
		if err := syscall.Statfs(filepath.Join(h.root, m), &st); err != nil {
			continue
		}
		bs := float64(st.Bsize)
		r.disks = append(r.disks, disk{dev: f[0], fstype: f[2], mount: m, size: float64(st.Blocks) * bs, free: float64(st.Bfree) * bs, avail: float64(st.Bavail) * bs,
			ro: len(f) > 3 && slices.Contains(strings.Split(f[3], ","), "ro")})
	}
	return r, nil
}
