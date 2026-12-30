package collect

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// exporter reads another machine through its node_exporter or
// windows_exporter.
type exporter struct {
	url    string
	client *http.Client
	filter int // the one of filters that this machine takes
}

// filters ask only for what is shown. An exporter refuses the whole request
// when it lacks one of the collectors, so every system has a list of its own;
// the last one takes all there is.
var filters = [][]string{
	{"cpu", "hwmon", "meminfo", "netdev", "loadavg", "filesystem", "stat"},       // Linux
	{"cpu", "thermal", "meminfo", "netdev", "loadavg", "filesystem", "boottime"}, // macOS
	{"cpu", "meminfo", "netdev", "loadavg", "filesystem", "boottime"},            // FreeBSD
	{"cpu", "memory", "net", "logical_disk", "system", "thermalzone"},            // Windows
	{"cpu", "memory", "net", "logical_disk", "system"},                           // the same as it is installed
	nil,
}

var errOther = errors.New("the exporter has other collectors")

func (e *exporter) read(ctx context.Context) (*reading, error) {
	var err error
	for range filters {
		var r *reading
		if r, err = e.ask(ctx, filters[e.filter]); !errors.Is(err, errOther) {
			return r, err
		}
		e.filter = (e.filter + 1) % len(filters)
	}
	return nil, err
}

func (e *exporter) ask(ctx context.Context, collectors []string) (*reading, error) {
	u := strings.TrimRight(strings.TrimSuffix(e.url, "/metrics"), "/") + "/metrics"
	for i, c := range collectors {
		u += map[bool]string{true: "?", false: "&"}[i == 0] + "collect[]=" + c
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	res, err := e.client.Do(req)
	var long *url.Error // it repeats the whole address
	if errors.As(err, &long) {
		err = long.Err
		if long.Timeout() {
			err = errors.New("no answer in time")
		} else if errors.Is(err, syscall.ECONNREFUSED) {
			err = errors.New("connection refused")
		}
	}
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest:
		return nil, fmt.Errorf("%w: status 400", errOther)
	default:
		return nil, fmt.Errorf("the exporter: status %d", res.StatusCode)
	}
	return parseExporter(io.LimitReader(res.Body, 8<<20), time.Now())
}

// parser gathers the lines of an exporter. What the systems call by names of
// their own ends up in one place.
type parser struct {
	r     *reading
	chips map[string]string
	temps []temp
	disks map[string]*disk
	order []string
	mem   map[string]float64 // of macOS and FreeBSD
	skip  map[string]bool    // volumes that are not disks
}

func (p *parser) net(dev string, way int, v float64) {
	x := p.r.net[dev]
	x[way] = v
	p.r.net[dev] = x
}

func (p *parser) disk(mount, dev, fstype string) *disk {
	d := p.disks[mount]
	if d == nil {
		d = &disk{dev: dev, fstype: fstype, mount: mount}
		p.disks[mount] = d
		p.order = append(p.order, mount)
	}
	return d
}

func (p *parser) node(name string, l map[string]string, v float64) {
	r := p.r
	switch name {
	case "cpu_seconds_total":
		r.total += v
		if l["mode"] == "idle" {
			r.idle += v
		}
	case "load1":
		r.load = v
	case "memory_MemTotal_bytes", "memory_total_bytes", "memory_size_bytes":
		r.memTotal = v
	case "memory_MemAvailable_bytes":
		r.memAvail = v
	case "memory_internal_bytes", "memory_purgeable_bytes", "memory_wired_bytes", "memory_compressed_bytes",
		"memory_free_bytes", "memory_inactive_bytes", "memory_cache_bytes":
		p.mem[strings.TrimSuffix(strings.TrimPrefix(name, "memory_"), "_bytes")] = v
	case "boot_time_seconds":
		r.boot = v
	case "network_receive_bytes_total":
		p.net(l["device"], 0, v)
	case "network_transmit_bytes_total":
		p.net(l["device"], 1, v)
	case "hwmon_chip_names":
		p.chips[l["chip"]] = l["chip_name"]
	case "hwmon_temp_celsius":
		p.temps = append(p.temps, temp{l["chip"], v})
	case "cpu_temperature_celsius": // FreeBSD
		p.temps = append(p.temps, temp{"cpu", v})
	case "thermal_temperature_celsius": // macOS
		switch s := strings.ToLower(l["sensor"]); {
		case strings.Contains(s, "tdie"), strings.Contains(s, "acc mtr"):
			p.temps = append(p.temps, temp{"cpu", v})
		case strings.Contains(s, "nand"):
			p.temps = append(p.temps, temp{"nvme", v})
		}
	case "filesystem_size_bytes":
		p.disk(l["mountpoint"], l["device"], l["fstype"]).size = v
	case "filesystem_free_bytes":
		p.disk(l["mountpoint"], l["device"], l["fstype"]).free = v
	case "filesystem_avail_bytes":
		p.disk(l["mountpoint"], l["device"], l["fstype"]).avail = v
	case "filesystem_readonly":
		p.disk(l["mountpoint"], l["device"], l["fstype"]).ro = v == 1
	}
}

func (p *parser) windows(name string, l map[string]string, v float64) {
	r := p.r
	switch name {
	case "cpu_time_total":
		switch l["mode"] {
		case "idle":
			r.idle += v
			r.total += v
		case "user", "privileged": // the time of interrupts is a part of privileged
			r.total += v
		}
	case "memory_physical_total_bytes", "cs_physical_memory_bytes":
		r.memTotal = v
	case "memory_available_bytes":
		r.memAvail = v
	case "system_boot_time_timestamp", "system_boot_time_timestamp_seconds", "system_system_up_time":
		r.boot = v
		if v < 1e9 { // some versions tell how long it has been up
			r.boot = float64(r.at.Unix()) - v
		}
	case "net_bytes_received_total":
		p.net(l["nic"], 0, v)
	case "net_bytes_sent_total":
		p.net(l["nic"], 1, v)
	case "thermalzone_temperature_celsius":
		p.temps = append(p.temps, temp{"acpitz", v})
	case "logical_disk_size_bytes":
		p.disk(l["volume"], l["volume"], "ntfs").size = v
	case "logical_disk_free_bytes":
		d := p.disk(l["volume"], l["volume"], "ntfs")
		d.free, d.avail = v, v
	case "logical_disk_readonly":
		p.disk(l["volume"], l["volume"], "ntfs").ro = v == 1
	case "logical_disk_info":
		if l["type"] == "cdrom" {
			p.skip[l["volume"]] = true
		}
	}
}

func parseExporter(in io.Reader, now time.Time) (*reading, error) {
	r := &reading{at: now, net: map[string][2]float64{}}
	p := &parser{r: r, chips: map[string]string{}, disks: map[string]*disk{}, mem: map[string]float64{}, skip: map[string]bool{}}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		read := p.node
		line, ok := strings.CutPrefix(sc.Text(), "node_")
		if !ok {
			if line, ok = strings.CutPrefix(line, "windows_"); !ok {
				continue
			}
			read = p.windows
		}
		if name, l, v, ok := parseLine(line); ok && !math.IsNaN(v) {
			read(name, l, v)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if r.total == 0 || r.memTotal == 0 {
		return nil, fmt.Errorf("%w: no cpu or memory numbers", errOther)
	}
	if m := p.mem; r.memAvail == 0 && len(m) > 0 {
		if used, mac := m["internal"]; mac { // as the Activity Monitor counts it
			r.memAvail = max(0, r.memTotal-(used-m["purgeable"]+m["wired"]+m["compressed"]))
		} else {
			r.memAvail = m["free"] + m["inactive"] + m["cache"]
		}
	}
	for _, t := range p.temps {
		r.temps = append(r.temps, temp{t.chip + " " + p.chips[t.chip], t.v})
	}
	for _, m := range p.order {
		if !p.skip[m] {
			r.disks = append(r.disks, *p.disks[m])
		}
	}
	return r, nil
}

// parseLine reads `name{a="b",c="d"} 1.5`.
func parseLine(line string) (string, map[string]string, float64, bool) {
	i := strings.IndexAny(line, "{ ")
	if i < 0 {
		return "", nil, 0, false
	}
	name, rest := line[:i], line[i:]
	var l map[string]string
	if rest[0] == '{' {
		l = map[string]string{}
		rest = rest[1:]
		for {
			rest = strings.TrimLeft(rest, ", ")
			if rest == "" {
				return "", nil, 0, false
			}
			if rest[0] == '}' {
				rest = rest[1:]
				break
			}
			k, after, ok := strings.Cut(rest, `="`)
			if !ok {
				return "", nil, 0, false
			}
			var v strings.Builder
			j := 0
			for ; j < len(after) && after[j] != '"'; j++ {
				if after[j] == '\\' && j+1 < len(after) {
					j++
					if after[j] == 'n' {
						v.WriteByte('\n')
						continue
					}
				}
				v.WriteByte(after[j])
			}
			if j == len(after) {
				return "", nil, 0, false
			}
			l[k], rest = v.String(), after[j+1:]
		}
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return "", nil, 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	return name, l, v, err == nil
}
