package collect

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// exporter reads another machine through its node_exporter.
type exporter struct {
	url    string
	client *http.Client
}

func (e *exporter) read(ctx context.Context) (*reading, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(strings.TrimSuffix(e.url, "/metrics"), "/")+
		"/metrics?collect[]=cpu&collect[]=hwmon&collect[]=meminfo&collect[]=netdev&collect[]=loadavg&collect[]=filesystem&collect[]=stat", nil)
	if err != nil {
		return nil, err
	}
	res, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("node_exporter: status %d", res.StatusCode)
	}
	return parseExporter(io.LimitReader(res.Body, 8<<20), time.Now())
}

func parseExporter(in io.Reader, now time.Time) (*reading, error) {
	r := &reading{at: now, net: map[string][2]float64{}}
	type sensor struct {
		chip string
		v    float64
	}
	var sensors []sensor
	chips := map[string]string{}
	disks := map[string]*disk{}
	var order []string
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "node_") {
			continue
		}
		name, l, v, ok := parseLine(line)
		if !ok || math.IsNaN(v) {
			continue
		}
		switch name {
		case "node_cpu_seconds_total":
			r.total += v
			if l["mode"] == "idle" {
				r.idle += v
			}
		case "node_load1":
			r.load = v
		case "node_memory_MemTotal_bytes":
			r.memTotal = v
		case "node_memory_MemAvailable_bytes":
			r.memAvail = v
		case "node_boot_time_seconds":
			r.boot = v
		case "node_network_receive_bytes_total":
			x := r.net[l["device"]]
			x[0] = v
			r.net[l["device"]] = x
		case "node_network_transmit_bytes_total":
			x := r.net[l["device"]]
			x[1] = v
			r.net[l["device"]] = x
		case "node_hwmon_chip_names":
			chips[l["chip"]] = l["chip_name"]
		case "node_hwmon_temp_celsius":
			sensors = append(sensors, sensor{l["chip"], v})
		case "node_filesystem_size_bytes", "node_filesystem_free_bytes", "node_filesystem_avail_bytes":
			m := l["mountpoint"]
			d := disks[m]
			if d == nil {
				d = &disk{dev: l["device"], fstype: l["fstype"], mount: m}
				disks[m] = d
				order = append(order, m)
			}
			switch name {
			case "node_filesystem_size_bytes":
				d.size = v
			case "node_filesystem_free_bytes":
				d.free = v
			default:
				d.avail = v
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if r.total == 0 || r.memTotal == 0 {
		return nil, fmt.Errorf("node_exporter: no cpu or memory numbers")
	}
	for _, s := range sensors {
		r.temps = append(r.temps, temp{s.chip + " " + chips[s.chip], s.v})
	}
	for _, m := range order {
		r.disks = append(r.disks, *disks[m])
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
