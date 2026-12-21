package collect

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const metrics = `# HELP node_cpu_seconds_total x
node_cpu_seconds_total{cpu="0",mode="idle"} %v
node_cpu_seconds_total{cpu="0",mode="user"} %v
node_load1 0.5
node_memory_MemTotal_bytes 1000
node_memory_MemAvailable_bytes 250
node_boot_time_seconds 1.7e+09
node_network_receive_bytes_total{device="eth0"} %v
node_network_transmit_bytes_total{device="eth0"} 500
node_network_receive_bytes_total{device="veth1"} 9e+12
node_network_transmit_bytes_total{device="veth1"} 9e+12
node_hwmon_chip_names{chip="pci0000:00_18_3",chip_name="k10temp"} 1
node_hwmon_temp_celsius{chip="pci0000:00_18_3",sensor="temp1"} 55
node_hwmon_temp_celsius{chip="nvme_nvme0",sensor="temp1"} 40
node_hwmon_temp_celsius{chip="nvme_nvme0",sensor="temp2"} 65261
node_filesystem_size_bytes{device="/dev/a",fstype="ext4",mountpoint="/"} 100
node_filesystem_free_bytes{device="/dev/a",fstype="ext4",mountpoint="/"} 20
node_filesystem_avail_bytes{device="/dev/a",fstype="ext4",mountpoint="/"} 15
node_filesystem_size_bytes{device="/dev/a",fstype="ext4",mountpoint="/var/lib/x y"} 100
node_filesystem_size_bytes{device="tmpfs",fstype="tmpfs",mountpoint="/tmp"} 100
`

func TestExporter(t *testing.T) {
	now := time.Now()
	a, err := parseExporter(strings.NewReader(fmt.Sprintf(metrics, 100, 100, 1000)), now)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := parseExporter(strings.NewReader(fmt.Sprintf(metrics, 107.5, 102.5, 6000)), now.Add(10*time.Second))
	s := sample(b, a, busiest(b.net), nil)
	if s.Net != "eth0" || *s.CPU != 25 || *s.Rx != 500 || *s.Tx != 0 || s.Mem() != 75 || *s.Temp != 55 || *s.NVMe != 40 {
		t.Errorf("%+v cpu %v rx %v", s, *s.CPU, *s.Rx)
	}
	if len(s.Disks) != 1 || s.Disks[0].Mount != "/" || math.Abs(s.Disks[0].Pct-100*80.0/95) > 0.01 {
		t.Errorf("%+v", s.Disks)
	}
	if first := sample(a, nil, "eth0", nil); first.CPU != nil || first.Rx != nil {
		t.Error("a rate from one reading")
	}
	if s := sample(a, b, "eth0", nil); s.Rx != nil {
		t.Error("a rate from a counter that went back")
	}
}

func TestExporterWithoutNumbers(t *testing.T) {
	if _, err := parseExporter(strings.NewReader("<html>login</html>"), time.Now()); err == nil {
		t.Error("no error")
	}
}

func TestLocal(t *testing.T) {
	root := t.TempDir()
	for p, s := range map[string]string{
		"proc/stat":                          "cpu  10 0 10 80 0 0 0 0 5 0\ncpu0 1 1 1 1\nbtime 1700000000\n",
		"proc/meminfo":                       "MemTotal: 100 kB\nMemFree: 1 kB\nMemAvailable: 40 kB\n",
		"proc/loadavg":                       "1.25 1 1 1/2 3\n",
		"proc/1/net/dev":                     "Inter-|\n face |\n  eth0: 100 0 0 0 0 0 0 0 200 0\n    lo: 9 0 0 0 0 0 0 0 9 0\n",
		"proc/1/mounts":                      "/dev/a / ext4 rw 0 0\nproc /proc proc rw 0 0\n",
		"sys/class/hwmon/hwmon0/name":        "coretemp\n",
		"sys/class/hwmon/hwmon0/temp1_input": "61000\n",
	} {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755)
		_ = os.WriteFile(filepath.Join(root, p), []byte(s), 0o644)
	}
	r, err := (&local{root}).read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s := sample(r, nil, busiest(r.net), nil)
	if r.total != 100 || r.idle != 80 || s.Net != "eth0" || *s.Temp != 61 || s.Load != 1.25 || s.Mem() != 60 || len(s.Disks) != 1 {
		t.Errorf("%+v %+v", r, s)
	}
	if _, err := (&local{t.TempDir()}).read(context.Background()); err == nil {
		t.Error("an empty root is not an error")
	}
}

func TestDocker(t *testing.T) {
	calls := 0
	start := time.Unix(1_800_000_000, 0).UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/containers/json" {
			fmt.Fprint(w, `[{"Id":"a","Names":["/web"],"Image":"x","State":"running","Status":"Up 3 days (unhealthy)"},
				{"Id":"b","Names":["/job"],"State":"exited","Status":"Exited (0) 2 hours ago"}]`)
			return
		}
		calls++
		fmt.Fprintf(w, `{"read":%q,"cpu_stats":{"cpu_usage":{"total_usage":%d},"online_cpus":4},"memory_stats":{"usage":300,"stats":{"inactive_file":100}}}`,
			start.Add(time.Duration(calls)*10*time.Second).Format(time.RFC3339Nano), calls*20_000_000_000)
	}))
	defer srv.Close()
	d := newDocker(srv.URL)
	if l, err := d.list(context.Background()); err != nil || l[1].Known {
		t.Fatal(l, err)
	}
	l, _ := d.list(context.Background())
	job, web := l[0], l[1]
	if web.CPU != 50 || web.Mem != 200 || web.Health != "unhealthy" || web.Up() || web.Since != "Up 3 days" {
		t.Errorf("%+v", web)
	}
	if job.Up() || job.Since != "Exited (0) 2 hours ago" || calls != 2 {
		t.Errorf("%+v, %d calls", job, calls)
	}
}
