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

// What the exporters of other systems really say, shortened.
const mac = `node_cpu_seconds_total{cpu="0",mode="idle"} 900
node_cpu_seconds_total{cpu="0",mode="user"} 100
node_boot_time_seconds 1.798500122371002e+09
node_load1 2.5
node_memory_active_bytes 4.0e+09
node_memory_compressed_bytes 6e+09
node_memory_free_bytes 2e+08
node_memory_inactive_bytes 3.9e+09
node_memory_internal_bytes 5e+09
node_memory_purgeable_bytes 1e+09
node_memory_total_bytes 1.6e+10
node_memory_wired_bytes 2e+09
node_thermal_temperature_celsius{sensor="PMU tdie1"} 51
node_thermal_temperature_celsius{sensor="PMU tcal"} 77
node_thermal_temperature_celsius{sensor="NAND CH0 temp"} 38
node_network_receive_bytes_total{device="en1"} 1.28e+11
node_network_receive_bytes_total{device="lo0"} 1.31e+13
node_network_receive_bytes_total{device="utun4"} 1.31e+13
node_filesystem_size_bytes{device="/dev/disk3s1s1",device_error="",fstype="apfs",mountpoint="/"} 2.45e+11
node_filesystem_free_bytes{device="/dev/disk3s1s1",device_error="",fstype="apfs",mountpoint="/"} 4.9e+10
node_filesystem_avail_bytes{device="/dev/disk3s1s1",device_error="",fstype="apfs",mountpoint="/"} 4.9e+10
node_filesystem_readonly{device="/dev/disk3s1s1",device_error="",fstype="apfs",mountpoint="/"} 1
node_filesystem_size_bytes{device="/dev/disk3s5",device_error="",fstype="apfs",mountpoint="/System/Volumes/Data"} 2.45e+11
node_filesystem_size_bytes{device="/dev/disk5s1",device_error="",fstype="apfs",mountpoint="/Volumes/Backups of Mac"} 1.6e+13
node_filesystem_size_bytes{device="/dev/disk9s1",device_error="",fstype="hfs",mountpoint="/Volumes/Installer"} 1e+08
node_filesystem_readonly{device="/dev/disk9s1",device_error="",fstype="hfs",mountpoint="/Volumes/Installer"} 1
node_filesystem_size_bytes{device="/dev/disk7s1",device_error="",fstype="apfs",mountpoint="/private/var/run/com.apple.security.cryptexd/mnt/x"} 1e+10
`

const windows = `windows_cpu_time_total{core="0,0",mode="dpc"} 26
windows_cpu_time_total{core="0,0",mode="idle"} 600
windows_cpu_time_total{core="0,0",mode="interrupt"} 31
windows_cpu_time_total{core="0,0",mode="privileged"} 100
windows_cpu_time_total{core="0,0",mode="user"} 300
windows_logical_disk_free_bytes{volume="C:"} 1.5e+11
windows_logical_disk_free_bytes{volume="D:"} 0
windows_logical_disk_free_bytes{volume="HarddiskVolume1"} 1e+07
windows_logical_disk_info{disk="",filesystem="UDF",serial_number="1",type="cdrom",volume="D:",volume_name=""} 1
windows_logical_disk_size_bytes{volume="C:"} 2.5e+11
windows_logical_disk_size_bytes{volume="D:"} 4e+09
windows_logical_disk_size_bytes{volume="HarddiskVolume1"} 2.05520896e+08
windows_memory_available_bytes 2e+09
windows_memory_physical_total_bytes 8e+09
windows_net_bytes_received_total{nic="Intel[R] Wi-Fi 6 AX201 160MHz"} 1.3e+10
windows_net_bytes_sent_total{nic="Intel[R] Wi-Fi 6 AX201 160MHz"} 5.6e+09
windows_system_boot_time_timestamp_seconds 326495
`

const bsd = `node_cpu_seconds_total{cpu="0",mode="idle"} 1
node_cpu_temperature_celsius{cpu="0"} 44
node_memory_size_bytes 1000
node_memory_free_bytes 100
node_memory_inactive_bytes 200
node_filesystem_size_bytes{device="zroot/ROOT/default",fstype="zfs",mountpoint="/"} 100
node_filesystem_free_bytes{device="zroot/ROOT/default",fstype="zfs",mountpoint="/"} 70
node_filesystem_avail_bytes{device="zroot/ROOT/default",fstype="zfs",mountpoint="/"} 70
`

func TestOtherSystems(t *testing.T) {
	now := time.Unix(1_798_650_000, 0)
	for _, x := range []struct {
		name, text, net string
		mem, temp, disk float64
		boot            int64
	}{
		{"macOS", mac, "en1", 75, 51, 80, 1798500122},
		{"Windows", windows, "Intel[R] Wi-Fi 6 AX201 160MHz", 75, 0, 40, 1_798_650_000 - 326495},
		{"FreeBSD", bsd, "", 70, 44, 30, 0},
	} {
		r, err := parseExporter(strings.NewReader(x.text), now)
		if err != nil {
			t.Fatal(x.name, err)
		}
		s := sample(r, nil, busiest(r.net), nil)
		temp := 0.0
		if s.Temp != nil {
			temp = *s.Temp
		}
		if math.Abs(s.Mem()-x.mem) > 0.01 || temp != x.temp || s.Net != x.net || s.Boot != x.boot {
			t.Errorf("%s: memory %.1f, %.0f °C, %q, boot %d", x.name, s.Mem(), temp, s.Net, s.Boot)
		}
		if len(s.Disks) != 1 || math.Abs(s.Disks[0].Pct-x.disk) > 0.01 {
			t.Errorf("%s: %+v", x.name, s.Disks)
		}
	}
	r, _ := parseExporter(strings.NewReader(windows), now)
	if r.idle != 600 || r.total != 1000 {
		t.Errorf("idle %v of %v", r.idle, r.total)
	}
}

// An exporter refuses a request that names a collector it does not have.
func TestTheRightCollectorsAreFound(t *testing.T) {
	for _, x := range []struct{ has, text string }{
		{"cpu meminfo netdev loadavg filesystem hwmon stat", fmt.Sprintf(metrics, 1, 1, 1)},
		{"cpu meminfo netdev loadavg filesystem thermal boottime", mac},
		{"cpu memory net logical_disk system", windows},
		{"cpu meminfo", bsd},
	} {
		asked := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked++
			for _, c := range r.URL.Query()["collect[]"] {
				if !strings.Contains(" "+x.has+" ", " "+c+" ") {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			fmt.Fprint(w, x.text)
		}))
		e := &exporter{url: srv.URL, client: srv.Client()}
		_, err := e.read(context.Background())
		before := asked
		_, err2 := e.read(context.Background())
		srv.Close()
		if err != nil || err2 != nil || asked != before+1 {
			t.Errorf("%s: %v, %v, asked %d times, then %d", x.has, err, err2, before, asked-before)
		}
	}
}
