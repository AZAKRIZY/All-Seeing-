package host

import (
	"strings"
	"testing"
	"time"
)

func TestParseStat(t *testing.T) {
	in := `cpu  100 0 50 800 40 5 5 0 0 0
cpu0 50 0 25 400 20 2 3 0 0 0
cpu1 50 0 25 400 20 3 2 0 0 0
intr 12345
ctxt 999`
	c, n, err := parseStat(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || c.total != 1000 || c.idle != 840 || c.iowait != 40 {
		t.Fatalf("got %+v, n=%d", c, n)
	}
}

func TestParseMeminfo(t *testing.T) {
	m, err := parseMeminfo(strings.NewReader("MemTotal:       2048 kB\nMemAvailable:   1024 kB\nHugePages_Total:       0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if m["MemTotal"] != 2048*1024 || m["MemAvailable"] != 1024*1024 || m["HugePages_Total"] != 0 {
		t.Fatalf("got %v", m)
	}
}

func TestParseNetDev(t *testing.T) {
	in := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 9999 10 0 0 0 0 0 0 9999 10 0 0 0 0 0 0
  eth0: 1000 10 0 0 0 0 0 0 2000 20 0 0 0 0 0 0
docker0: 500 5 0 0 0 0 0 0 500 5 0 0 0 0 0 0
vethabc: 500 5 0 0 0 0 0 0 500 5 0 0 0 0 0 0
br-1234: 500 5 0 0 0 0 0 0 500 5 0 0 0 0 0 0
  ens4: 1 1 0 0 0 0 0 0 2 1 0 0 0 0 0 0`
	rx, tx, err := parseNetDev(strings.NewReader(in))
	if err != nil || rx != 1001 || tx != 2002 {
		t.Fatalf("rx=%d tx=%d err=%v", rx, tx, err)
	}
}

func TestParseLoadavg(t *testing.T) {
	l1, l5, l15, err := parseLoadavg("0.50 1.25 2.00 1/234 5678\n")
	if err != nil || l1 != 0.5 || l5 != 1.25 || l15 != 2 {
		t.Fatalf("%v %v %v %v", l1, l5, l15, err)
	}
}

func TestRate(t *testing.T) {
	if r := rate(100, 50, time.Second); r != 0 {
		t.Fatalf("counter reset should give 0, got %v", r)
	}
	if r := rate(100, 300, 2*time.Second); r != 100 {
		t.Fatalf("got %v", r)
	}
}

func TestHistoryFieldsMatchValues(t *testing.T) {
	disks := []string{"/", "/data"}
	s := Sample{Disks: []Disk{{Mount: "/"}, {Mount: "/data"}}}
	if len(HistoryFields(disks)) != len(s.HistoryValues()) {
		t.Fatal("host history fields and values differ in length")
	}
}
