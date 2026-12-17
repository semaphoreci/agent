package jobmetrics

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Counters is one read of the machine's cumulative counters.
type Counters struct {
	CPUTotal  uint64 // jiffies, every state including steal
	CPUIdle   uint64 // idle + iowait
	CPUSteal  uint64
	MemTotal  int64 // bytes
	MemUsed   int64 // bytes: MemTotal - MemAvailable
	DiskRead  uint64
	DiskWrite uint64
	DiskROps  uint64
	DiskWOps  uint64
	NetRX     uint64
	NetTX     uint64
	NetRXP    uint64
	NetTXP    uint64
	Peers     int64
	UDP       int64
}

// ProcFS reads counters from a proc and sys root (tests point it at fixtures).
type ProcFS struct {
	Proc string
	Sys  string
}

// DefaultFS reads the real /proc and /sys.
var DefaultFS = ProcFS{Proc: "/proc", Sys: "/sys"}

// Read returns the current counters. CPU and memory are required; disk,
// network and connection tracking are best effort (zero when unreadable).
func (fs ProcFS) Read() (*Counters, error) {
	return fs.read(true)
}

// read skips connection tracking when conntrack is false (Peers and UDP
// stay zero): the table can be large, so callers read it less often.
func (fs ProcFS) read(conntrack bool) (*Counters, error) {
	c := &Counters{}
	if err := fs.readCPU(c); err != nil {
		return nil, err
	}
	if err := fs.readMem(c); err != nil {
		return nil, err
	}
	fs.readDisk(c)
	fs.readNet(c)
	if conntrack {
		fs.readConntrack(c)
	}
	return c, nil
}

func (fs ProcFS) readCPU(c *Counters) error {
	f, err := os.Open(filepath.Join(fs.Proc, "stat"))
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 9 || fields[0] != "cpu" {
			continue
		}
		// user nice system idle iowait irq softirq steal [guest guest_nice]
		// guest time is already included in user/nice.
		var v [8]uint64
		for i := 0; i < 8; i++ {
			v[i], _ = strconv.ParseUint(fields[i+1], 10, 64)
		}
		for _, x := range v {
			c.CPUTotal += x
		}
		c.CPUIdle = v[3] + v[4]
		c.CPUSteal = v[7]
		return nil
	}
	return io.ErrUnexpectedEOF
}

func (fs ProcFS) readMem(c *Counters) error {
	f, err := os.Open(filepath.Join(fs.Proc, "meminfo"))
	if err != nil {
		return err
	}
	defer f.Close()
	var total, avail int64 = -1, -1
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 2 {
			continue
		}
		kb, _ := strconv.ParseInt(fields[1], 10, 64)
		switch fields[0] {
		case "MemTotal:":
			total = kb * 1024
		case "MemAvailable:":
			avail = kb * 1024
		}
	}
	if total <= 0 || avail < 0 {
		return io.ErrUnexpectedEOF
	}
	c.MemTotal = total
	c.MemUsed = total - avail
	if c.MemUsed < 0 {
		c.MemUsed = 0
	}
	return nil
}

// readDisk sums whole physical disks only (partitions, device mapper, loop
// and ram devices would count the same I/O twice).
func (fs ProcFS) readDisk(c *Counters) {
	f, err := os.Open(filepath.Join(fs.Proc, "diskstats"))
	if err != nil {
		return
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 10 {
			continue
		}
		name := fields[2]
		if skipDisk(name) {
			continue
		}
		if _, err := os.Stat(filepath.Join(fs.Sys, "block", name, "device")); err != nil {
			continue
		}
		reads, _ := strconv.ParseUint(fields[3], 10, 64)
		sectorsR, _ := strconv.ParseUint(fields[5], 10, 64)
		writes, _ := strconv.ParseUint(fields[7], 10, 64)
		sectorsW, _ := strconv.ParseUint(fields[9], 10, 64)
		c.DiskROps += reads
		c.DiskWOps += writes
		c.DiskRead += sectorsR * 512
		c.DiskWrite += sectorsW * 512
	}
}

func skipDisk(name string) bool {
	for _, p := range []string{"loop", "ram", "zram", "dm-", "sr", "md"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// readNet sums physical interfaces (those backed by a device), so traffic
// that crosses a bridge or veth pair is not counted twice. Without any
// physical interface it falls back to everything except loopback.
func (fs ProcFS) readNet(c *Counters) {
	f, err := os.Open(filepath.Join(fs.Proc, "net", "dev"))
	if err != nil {
		return
	}
	defer f.Close()
	type ifc struct{ rx, rxp, tx, txp uint64 }
	var phys, all []ifc
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := s.Text()
		i := strings.IndexByte(line, ':')
		if i < 0 {
			continue
		}
		name := strings.TrimSpace(line[:i])
		fields := strings.Fields(line[i+1:])
		if len(fields) < 10 || name == "lo" {
			continue
		}
		var x ifc
		x.rx, _ = strconv.ParseUint(fields[0], 10, 64)
		x.rxp, _ = strconv.ParseUint(fields[1], 10, 64)
		x.tx, _ = strconv.ParseUint(fields[8], 10, 64)
		x.txp, _ = strconv.ParseUint(fields[9], 10, 64)
		all = append(all, x)
		if _, err := os.Stat(filepath.Join(fs.Sys, "class", "net", name, "device")); err == nil {
			phys = append(phys, x)
		}
	}
	use := phys
	if len(use) == 0 {
		use = all
	}
	for _, x := range use {
		c.NetRX += x.rx
		c.NetRXP += x.rxp
		c.NetTX += x.tx
		c.NetTXP += x.txp
	}
}

// maxConntrackLines bounds the work per sample on a machine with a huge table.
const maxConntrackLines = 65536

// readConntrack counts distinct remote addresses of tracked connections and
// UDP flows. Best effort: the table is only readable with enough privileges.
// Lines are scanned as bytes, without splitting them into fields, since the
// table can hold tens of thousands of entries.
func (fs ProcFS) readConntrack(c *Counters) {
	f, err := os.Open(filepath.Join(fs.Proc, "net", "nf_conntrack"))
	if err != nil {
		return
	}
	defer f.Close()
	peers := map[string]struct{}{}
	s := bufio.NewScanner(f)
	for n := 0; s.Scan() && n < maxConntrackLines; n++ {
		line := s.Bytes()
		// "ipv4     2 udp      17 ...": the protocol is the third field.
		if bytes.Equal(field(line, 2), udpProto) {
			c.UDP++
		}
		// The first dst= is the original direction's destination.
		i := bytes.Index(line, dstKey)
		if i < 0 {
			continue
		}
		ip := line[i+len(dstKey):]
		if j := bytes.IndexByte(ip, ' '); j >= 0 {
			ip = ip[:j]
		}
		if len(ip) == 0 || isLocal(ip) {
			continue
		}
		if _, ok := peers[string(ip)]; !ok { // the lookup does not allocate
			peers[string(ip)] = struct{}{}
		}
	}
	c.Peers = int64(len(peers))
}

var (
	udpProto = []byte("udp")
	dstKey   = []byte(" dst=")
)

// field returns the n-th space separated field of line (from 0), or nil.
func field(line []byte, n int) []byte {
	for i := 0; ; i++ {
		line = bytes.TrimLeft(line, " ")
		if len(line) == 0 {
			return nil
		}
		end := bytes.IndexByte(line, ' ')
		if end < 0 {
			end = len(line)
		}
		if i == n {
			return line[:end]
		}
		line = line[end:]
	}
}

func isLocal(ip []byte) bool {
	return bytes.HasPrefix(ip, []byte("127.")) || string(ip) == "::1"
}
