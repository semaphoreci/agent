package jobmetrics

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeFS is a proc and sys tree in a temporary directory.
type fakeFS struct {
	t    *testing.T
	root string
}

func newFakeFS(t *testing.T) *fakeFS {
	f := &fakeFS{t: t, root: t.TempDir()}
	f.write("proc/stat", "cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 100 0 100 700 100 0 0 0 0 0\n")
	f.write("proc/meminfo", "MemTotal:        4194304 kB\nMemFree:         1048576 kB\nMemAvailable:    3145728 kB\n")
	return f
}

func (f *fakeFS) write(path, content string) {
	p := filepath.Join(f.root, path)
	require.NoError(f.t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(f.t, os.WriteFile(p, []byte(content), 0o644))
}

func (f *fakeFS) device(path string) {
	require.NoError(f.t, os.MkdirAll(filepath.Join(f.root, path, "device"), 0o755))
}

func (f *fakeFS) fs() ProcFS {
	return ProcFS{Proc: filepath.Join(f.root, "proc"), Sys: filepath.Join(f.root, "sys")}
}

func Test__ReadParsesEveryCounter(t *testing.T) {
	f := newFakeFS(t)
	f.write("proc/stat", "cpu  10 20 30 400 50 6 7 8 9 10\nintr 1 2 3\n")
	f.write("proc/diskstats", ""+
		"   7       0 loop0 99 0 99 0 99 0 99 0 0 0 0\n"+
		" 259       0 nvme0n1 10 0 200 0 20 0 400 0 0 0 0\n"+
		" 259       1 nvme0n1p1 10 0 200 0 20 0 400 0 0 0 0\n"+
		" 253       0 dm-0 5 0 50 0 5 0 50 0 0 0 0\n"+
		"   8       0 sdb 1 0 2 0 3 0 4 0 0 0 0\n")
	f.device("sys/block/nvme0n1")
	f.device("sys/block/sdb")
	f.write("proc/net/dev", "Inter-|   Receive                                                |  Transmit\n"+
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n"+
		"    lo: 1000 10 0 0 0 0 0 0 1000 10 0 0 0 0 0 0\n"+
		"  eth0: 5000 50 0 0 0 0 0 0 3000 30 0 0 0 0 0 0\n"+
		"docker0: 700 7 0 0 0 0 0 0 800 8 0 0 0 0 0 0\n"+
		"vethab: 700 7 0 0 0 0 0 0 800 8 0 0 0 0 0 0\n")
	f.device("sys/class/net/eth0")
	f.write("proc/net/nf_conntrack", ""+
		"ipv4     2 tcp      6 431999 ESTABLISHED src=10.0.0.5 dst=1.2.3.4 sport=1 dport=443 src=1.2.3.4 dst=10.0.0.5 sport=443 dport=1\n"+
		"ipv4     2 tcp      6 431999 ESTABLISHED src=10.0.0.5 dst=1.2.3.4 sport=2 dport=443 src=1.2.3.4 dst=10.0.0.5 sport=443 dport=2\n"+
		"ipv4     2 udp      17 29 src=10.0.0.5 dst=8.8.8.8 sport=3 dport=53 src=8.8.8.8 dst=10.0.0.5 sport=53 dport=3\n"+
		"ipv4     2 tcp      6 10 TIME_WAIT src=127.0.0.1 dst=127.0.0.1 sport=4 dport=80 src=127.0.0.1 dst=127.0.0.1 sport=80 dport=4\n")

	c, err := f.fs().Read()
	require.NoError(t, err)

	// guest and guest_nice are already part of user and nice.
	assert.Equal(t, uint64(10+20+30+400+50+6+7+8), c.CPUTotal)
	assert.Equal(t, uint64(450), c.CPUIdle)
	assert.Equal(t, uint64(8), c.CPUSteal)
	assert.Equal(t, int64(4194304*1024), c.MemTotal)
	assert.Equal(t, int64(1048576*1024), c.MemUsed)

	// Whole physical disks only: no loop, partition or device mapper.
	assert.Equal(t, uint64(11), c.DiskROps)
	assert.Equal(t, uint64(23), c.DiskWOps)
	assert.Equal(t, uint64(202*512), c.DiskRead)
	assert.Equal(t, uint64(404*512), c.DiskWrite)

	// Physical NICs only: no loopback, bridge or veth.
	assert.Equal(t, uint64(5000), c.NetRX)
	assert.Equal(t, uint64(3000), c.NetTX)
	assert.Equal(t, uint64(50), c.NetRXP)
	assert.Equal(t, uint64(30), c.NetTXP)

	assert.Equal(t, int64(2), c.Peers)
	assert.Equal(t, int64(1), c.UDP)
}

func Test__ReadFallsBackToEveryInterfaceWithoutPhysicalOnes(t *testing.T) {
	f := newFakeFS(t)
	f.write("proc/net/dev", "h\nh\n    lo: 1 1 0 0 0 0 0 0 1 1 0 0 0 0 0 0\n ens5: 10 1 0 0 0 0 0 0 20 2 0 0 0 0 0 0\n")

	c, err := f.fs().Read()
	require.NoError(t, err)
	assert.Equal(t, uint64(10), c.NetRX)
	assert.Equal(t, uint64(20), c.NetTX)
}

func Test__ReadNeedsCPUAndMemory(t *testing.T) {
	f := newFakeFS(t)
	require.NoError(t, os.Remove(filepath.Join(f.root, "proc/meminfo")))
	_, err := f.fs().Read()
	assert.Error(t, err)

	f = newFakeFS(t)
	f.write("proc/stat", "intr 1 2 3\n")
	_, err = f.fs().Read()
	assert.Error(t, err)

	f = newFakeFS(t)
	f.write("proc/meminfo", "MemTotal: 100 kB\n")
	_, err = f.fs().Read()
	assert.Error(t, err, "MemAvailable is required")
}

func Test__ReadToleratesMissingOptionalSources(t *testing.T) {
	f := newFakeFS(t)
	c, err := f.fs().Read()
	require.NoError(t, err)
	assert.Zero(t, c.DiskRead)
	assert.Zero(t, c.NetRX)
	assert.Zero(t, c.Peers)
}
