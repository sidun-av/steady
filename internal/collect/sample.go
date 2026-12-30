// Package collect reads the numbers of machines and containers.
package collect

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// Sample is a machine at one moment. A nil number is not known: rates need
// two readings, not every machine has sensors.
type Sample struct {
	At       int64    `json:"at"`  // unix milliseconds
	CPU      *float64 `json:"cpu"` // % of all threads busy
	Load     float64  `json:"load"`
	MemUsed  float64  `json:"memUsed"` // bytes
	MemTotal float64  `json:"memTotal"`
	Temp     *float64 `json:"temp"` // °C, the hottest CPU sensor
	NVMe     *float64 `json:"nvme"`
	Rx       *float64 `json:"rx"` // bytes/s
	Tx       *float64 `json:"tx"`
	Net      string   `json:"net"` // the interface of Rx and Tx
	Disks    []Disk   `json:"disks"`
	Boot     int64    `json:"boot"` // unix seconds
}

// Mem is the memory in use in percent.
func (s Sample) Mem() float64 {
	if s.MemTotal == 0 {
		return 0
	}
	return 100 * s.MemUsed / s.MemTotal
}

// Disk is one filesystem.
type Disk struct {
	Mount string  `json:"mount"`
	Size  float64 `json:"size"`
	Used  float64 `json:"used"`
	Pct   float64 `json:"pct"` // the way df counts it: without what is kept for root
	// ReadOnly is what Linux makes of a disk with errors.
	ReadOnly bool `json:"readOnly,omitempty"`
}

type disk struct {
	dev, fstype, mount string
	size, free, avail  float64
	ro                 bool
}

// reading is what a machine tells at one moment, before any arithmetic.
type reading struct {
	at                 time.Time
	idle, total        float64 // CPU seconds
	load               float64
	memTotal, memAvail float64
	net                map[string][2]float64 // interface → received, sent bytes
	temps              []temp
	disks              []disk
	boot               float64
}

type temp struct {
	chip string // "coretemp", "k10temp", "nvme", …
	v    float64
}

const maxGap = 40 * time.Second // a rate over a longer gap is not "now"

func virtual(dev string) bool {
	if dev == "lo" || dev == "lo0" {
		return true
	}
	for _, p := range []string{"utun", "awdl", "llw", "anpi", "gif", "stf", "bridge", "Loopback", "isatap", "Teredo", "veth", "docker", "br-", "tap", "fwbr", "fwpr", "fwln", "vnet", "virbr", "cni", "flannel", "cali", "ifb", "dummy"} {
		if strings.HasPrefix(dev, p) {
			return true
		}
	}
	return false
}

func busiest(net map[string][2]float64) string {
	best, name := -1.0, ""
	for d, v := range net {
		if s := v[0] + v[1]; !virtual(d) && (s > best || s == best && d < name) {
			best, name = s, d
		}
	}
	return name
}

var realFS = map[string]bool{"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true, "f2fs": true,
	"ntfs": true, "ntfs3": true, "exfat": true, "fuseblk": true, "nfs": true, "nfs4": true, "cifs": true, "smb3": true, "apfs": true, "hfs": true, "ufs": true, "bcachefs": true}

// notDisks are parts of a disk or of the system: the volumes that macOS keeps
// beside the one people use, backups, which fill their disk on purpose, and the
// partitions of Windows without a letter.
var notDisks = []string{"/boot", "/System/Volumes/", "/private/var/", "/Volumes/Recovery", "/Volumes/.timemachine", "/Volumes/Backups of ", "HarddiskVolume"}

// pick keeps the wanted disks: the named ones, or every real one once.
func pick(ds []disk, want []string) []Disk {
	var out []Disk
	if len(want) > 0 {
		for _, w := range want {
			for _, d := range ds {
				if d.mount == w && d.size > 0 {
					out = append(out, d.public())
					break
				}
			}
		}
		return out
	}
	byDev := map[string]disk{}
	for _, d := range ds {
		if !realFS[d.fstype] || d.size == 0 || slices.ContainsFunc(notDisks, func(p string) bool { return strings.HasPrefix(d.mount, p) }) {
			continue
		}
		if d.ro && strings.HasPrefix(d.mount, "/Volumes/") { // the image of an installer
			continue
		}
		if old, ok := byDev[d.dev]; !ok || len(d.mount) < len(old.mount) {
			byDev[d.dev] = d // a bind mount is the same disk
		}
	}
	for _, d := range byDev {
		out = append(out, d.public())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Mount < out[j].Mount })
	return out
}

func (d disk) public() Disk {
	used := d.size - d.free
	p := 0.0
	if used+d.avail > 0 {
		p = 100 * used / (used + d.avail)
	}
	return Disk{Mount: d.mount, Size: d.size, Used: used, Pct: p, ReadOnly: d.ro}
}

func hotter(cur *float64, v float64) *float64 {
	if cur == nil || v > *cur {
		return &v
	}
	return cur
}

// sample does the arithmetic: r now, prev the reading before.
func sample(r, prev *reading, dev string, disks []string) Sample {
	s := Sample{At: r.at.UnixMilli(), Load: r.load, MemTotal: r.memTotal, MemUsed: r.memTotal - r.memAvail, Net: dev,
		Disks: pick(r.disks, disks), Boot: int64(r.boot)}
	var other *float64
	for _, t := range r.temps {
		if t.v <= 0 || t.v >= 150 { // some sensors report nonsense
			continue
		}
		c := strings.ToLower(t.chip)
		switch {
		case strings.Contains(c, "coretemp"), strings.Contains(c, "k10temp"), strings.Contains(c, "zenpower"), strings.Contains(c, "cpu"):
			s.Temp = hotter(s.Temp, t.v)
		case strings.Contains(c, "nvme"):
			s.NVMe = hotter(s.NVMe, t.v)
		case strings.Contains(c, "soc"), strings.Contains(c, "acpitz"):
			other = hotter(other, t.v)
		}
	}
	if s.Temp == nil {
		s.Temp = other
	}
	if prev == nil || r.at.Sub(prev.at) > maxGap || !r.at.After(prev.at) {
		return s
	}
	if d := r.total - prev.total; d > 0 {
		v := math.Max(0, math.Min(100, 100*(1-(r.idle-prev.idle)/d)))
		s.CPU = &v
	}
	a, ok := r.net[dev]
	b, ok2 := prev.net[dev]
	if sec := r.at.Sub(prev.at).Seconds(); ok && ok2 && a[0] >= b[0] && a[1] >= b[1] {
		rx, tx := (a[0]-b[0])/sec, (a[1]-b[1])/sec
		s.Rx, s.Tx = &rx, &tx
	}
	return s
}
