//go:build !noslurm

package collector

import (
	"testing"

	"github.com/containerd/cgroups/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCgroupManagerV2(t *testing.T) {
	_, err := CEEMSExporterApp.Parse(
		[]string{
			"--path.cgroupfs", "testdata/sys/fs/cgroup",
			"--collector.cgroups.force-version", "v2",
		},
	)
	require.NoError(t, err)

	tests := []struct {
		name        string
		manager     manager
		mountPoints []string
		numCgroups  int
	}{
		{
			name:    "slurm",
			manager: slurm,
			mountPoints: []string{
				"testdata/sys/fs/cgroup/system.slice/slurmstepd.scope",
				"testdata/sys/fs/cgroup/system.slice/node0_slurmstepd.scope",
				"testdata/sys/fs/cgroup/system.slice/node1_slurmstepd.scope",
			},
			numCgroups: 9,
		},
		{
			name:    "lsf",
			manager: lsf,
			mountPoints: []string{
				"testdata/sys/fs/cgroup/lsf",
			},
			numCgroups: 3,
		},
		{
			name:        "libvirt",
			manager:     libvirt,
			mountPoints: []string{"testdata/sys/fs/cgroup/machine.slice"},
			numCgroups:  4,
		},
		{
			name:    "k8s",
			manager: k8s,
			mountPoints: []string{
				"testdata/sys/fs/cgroup/kubepods",
			},
			numCgroups: 10,
		},
	}

	noLogger := noOpLogger

	for _, test := range tests {
		manager, err := NewCgroupManager(test.manager, noLogger)
		require.NoError(t, err)

		assert.ElementsMatch(t, test.mountPoints, manager.mountPoints)
		assert.NotNil(t, manager.isChild)
		assert.NotNil(t, manager.ignoreProc)

		cgroups, err := manager.discover()
		require.NoError(t, err)
		assert.Len(t, cgroups, test.numCgroups)
	}
}

func TestNewCgroupManagerV1(t *testing.T) {
	_, err := CEEMSExporterApp.Parse(
		[]string{
			"--path.cgroupfs", "testdata/sys/fs/cgroup",
			"--collector.cgroups.force-version", "v1",
		},
	)
	require.NoError(t, err)

	tests := []struct {
		name        string
		manager     manager
		mountPoints []string
		numCgroups  int
	}{
		{
			name:    "slurm",
			manager: slurm,
			mountPoints: []string{
				"testdata/sys/fs/cgroup/cpu,cpuacct/slurm",
				"testdata/sys/fs/cgroup/cpu,cpuacct/slurm_host0",
				"testdata/sys/fs/cgroup/cpu,cpuacct/slurm_host1",
			},
			numCgroups: 9,
		},
		{
			name:        "lsf",
			manager:     lsf,
			mountPoints: []string{"testdata/sys/fs/cgroup/cpu,cpuacct/lsf"},
			numCgroups:  3,
		},
		{
			name:        "libvirt",
			manager:     libvirt,
			mountPoints: []string{"testdata/sys/fs/cgroup/cpu,cpuacct/machine.slice"},
			numCgroups:  4,
		},
		{
			name:    "k8s",
			manager: k8s,
			mountPoints: []string{
				"testdata/sys/fs/cgroup/cpu,cpuacct/kubepods",
			},
			numCgroups: 10,
		},
	}

	noLogger := noOpLogger

	for _, test := range tests {
		manager, err := NewCgroupManager(test.manager, noLogger)
		require.NoError(t, err)

		assert.ElementsMatch(t, test.mountPoints, manager.mountPoints)
		assert.NotNil(t, manager.isChild)
		assert.NotNil(t, manager.ignoreProc)

		cgroups, err := manager.discover()
		require.NoError(t, err)
		assert.Len(t, cgroups, test.numCgroups)
	}

	// Check error for unknown resource manager
	_, err = NewCgroupManager(-1, noOpLogger)
	assert.Error(t, err)
}

func TestNewCgroupCollector(t *testing.T) {
	_, err := CEEMSExporterApp.Parse(
		[]string{
			"--path.cgroupfs", "testdata/sys/fs/cgroup",
			"--collector.gpu.nvidia-smi-path", "testdata/nvidia-smi",
		},
	)
	require.NoError(t, err)

	// cgroup Manager
	cgManager := &cgroupManager{
		id:          libvirt,
		mode:        cgroups.Unified,
		mountPoints: []string{"testdata/sys/fs/cgroup/machine.slice"},
		idRegex:     libvirtCgroupPathRegex,
		isChild:     func(s string) bool { return false },
		ignoreProc:  func(s string) bool { return false },
	}

	// opts
	opts := cgroupOpts{
		collectExtendedMemStats: true,
		collectPSIStats:         true,
		collectBlockIOStats:     true,
	}

	collector, err := NewCgroupCollector(noOpLogger, cgManager, opts)
	require.NoError(t, err)

	// Create GPU SMI
	gpuSMI, err := NewGPUSMI(nil, noOpLogger)
	require.NoError(t, err)

	// Discover devices
	err = gpuSMI.Discover()
	require.NoError(t, err)

	// Setup background goroutine to capture metrics.
	metrics := make(chan prometheus.Metric)
	defer close(metrics)

	go func() {
		i := 0
		for range metrics {
			i++
		}
	}()

	cgroups, err := cgManager.discover()
	require.NoError(t, err)

	err = collector.Update(metrics, cgroups, gpuSMI)
	require.NoError(t, err)

	err = collector.Stop(t.Context())
	require.NoError(t, err)
}

func TestCgroupsV2Metrics(t *testing.T) {
	_, err := CEEMSExporterApp.Parse(
		[]string{
			"--path.cgroupfs", "testdata/sys/fs/cgroup",
			"--collector.cgroups.force-version", "v2",
		},
	)
	require.NoError(t, err)

	tests := []struct {
		name     string
		manager  manager
		expected cgMetric
	}{
		{
			name:    "slurm",
			manager: slurm,
			expected: cgMetric{
				cgroup: cgroup{uuid: "1009249", path: cgroupPath{rel: "/system.slice/slurmstepd.scope/job_1009249"}},
				cpuMetrics: &cpuMetrics{
					cpuUser:   new(60375.292848),
					cpuSystem: new(115.777502),
					cpuTotal:  new(60491.070351),
					cpus:      new(2000),
				},
				memoryMetrics: &memoryMetrics{
					memoryRSS:   new(4.098592768e+09),
					memoryCache: new(float64(0)),
					memoryUsed:  new(4.111491072e+09),
					memoryTotal: new(4.294967296e+09),
				},
				extendedMemoryMetrics: &extendedMemoryMetrics{
					memoryFailCount:       new(float64(0)),
					memswUsed:             new(float64(0)),
					memswTotal:            new(float64(1234)),
					memoryShMem:           new(float64(0)),
					memOOMKillsTotal:      new(float64(0)),
					memPgMajFaults:        new(float64(0)),
					memWorksetRefaultFile: new(float64(0)),
					memWorksetRefaultAnon: new(float64(0)),
				},
				rdmaMetrics: &rdmaMetrics{
					rdmaHCAHandles: map[string]*float64{"hfi1_0": new(float64(479)), "hfi1_1": new(float64(1479)), "hfi1_2": new(float64(2479))},
					rdmaHCAObjects: map[string]*float64{"hfi1_0": new(float64(340)), "hfi1_1": new(float64(1340)), "hfi1_2": new(float64(2340))},
				},
				err: false,
			},
		},
		{
			name:    "lsf",
			manager: lsf,
			expected: cgMetric{
				cgroup: cgroup{uuid: "1009249", path: cgroupPath{rel: "/lsf/cluster1/job.1009249.27179.1775318460"}, ncpus: 4},
				cpuMetrics: &cpuMetrics{
					cpuUser:   new(2796.546074),
					cpuSystem: new(1.233341),
					cpuTotal:  new(2797.779415),
					cpus:      new(4000),
				},
				memoryMetrics: &memoryMetrics{
					memoryRSS:   new(1.1776e+07),
					memoryCache: new(float64(192512)),
					memoryUsed:  new(1.4426112e+07),
					memoryTotal: new(float64(123456)),
				},
				extendedMemoryMetrics: &extendedMemoryMetrics{
					memoryFailCount:       new(float64(0)),
					memswUsed:             new(float64(0)),
					memswTotal:            new(float64(1234)),
					memoryShMem:           new(float64(0)),
					memOOMKillsTotal:      new(float64(0)),
					memPgMajFaults:        new(float64(1)),
					memWorksetRefaultFile: new(float64(0)),
					memWorksetRefaultAnon: new(float64(0)),
				},
				psiMetrics: &psiMetrics{
					memoryPressure: new(float64(0)),
					cpuPressure:    new(0.0067),
				},
				err: false,
			},
		},
		{
			name:    "libvirt",
			manager: libvirt,
			expected: cgMetric{
				cgroup: cgroup{uuid: "instance-00000002", path: cgroupPath{rel: "/machine.slice/machine-qemu\\x2d1\\x2dinstance\\x2d00000002.scope"}},
				cpuMetrics: &cpuMetrics{
					cpuUser:   new(60375.292848),
					cpuSystem: new(115.777502),
					cpuTotal:  new(60491.070351),
					cpus:      new(1000),
				},
				memoryMetrics: &memoryMetrics{
					memoryRSS:   new(4.098592768e+09),
					memoryCache: new(float64(0)),
					memoryUsed:  new(4.111491072e+09),
					memoryTotal: new(4.294967296e+09),
				},
				extendedMemoryMetrics: &extendedMemoryMetrics{
					memoryFailCount:       new(float64(0)),
					memswUsed:             new(float64(0)),
					memswTotal:            new(float64(1234)),
					memoryShMem:           new(float64(0)),
					memOOMKillsTotal:      new(float64(0)),
					memPgMajFaults:        new(float64(0)),
					memWorksetRefaultFile: new(float64(0)),
					memWorksetRefaultAnon: new(float64(0)),
				},
				psiMetrics: &psiMetrics{
					memoryPressure: new(float64(0)),
					cpuPressure:    new(float64(0)),
					blkioPressure:  new(0.433924),
				},
				blkioMetrics: &blkioMetrics{
					blkioReadBytes: map[string]*float64{
						"": new(3.0206976e+07),
					},
					blkioWriteBytes: map[string]*float64{
						"": new(1.00337664e+09),
					},
					blkioReadReqs: map[string]*float64{
						"": new(float64(1141)),
					},
					blkioWriteReqs: map[string]*float64{
						"": new(float64(14997)),
					},
				},
				err: false,
			},
		},
		{
			name:    "k8s",
			manager: k8s,
			expected: cgMetric{
				cgroup: cgroup{uuid: "6d06282c-0377-4527-9a0f-9968bc9c4102", path: cgroupPath{rel: "/kubepods/burstable/pod6d06282c-0377-4527-9a0f-9968bc9c4102"}},
				cpuMetrics: &cpuMetrics{
					cpuUser:   new(1.434007),
					cpuSystem: new(1.561373),
					cpuTotal:  new(2.995381),
					cpus:      new(78),
				},
				memoryMetrics: &memoryMetrics{
					memoryRSS:   new(1.1849728e+07),
					memoryCache: new(float64(335872)),
					memoryUsed:  new(1.30048e+07),
					memoryTotal: new(1.7825792e+08),
				},
				extendedMemoryMetrics: &extendedMemoryMetrics{
					memoryFailCount:       new(float64(0)),
					memswUsed:             new(float64(36864)),
					memswTotal:            new(float64(1234)),
					memoryShMem:           new(float64(0)),
					memOOMKillsTotal:      new(float64(0)),
					memPgMajFaults:        new(float64(3)),
					memWorksetRefaultFile: new(float64(0)),
					memWorksetRefaultAnon: new(float64(0)),
				},
				psiMetrics: &psiMetrics{
					memoryPressure: new(float64(0)),
					cpuPressure:    new(0.544266),
					blkioPressure:  new(0.16605),
				},
				blkioMetrics: &blkioMetrics{
					blkioReadBytes: map[string]*float64{
						"": new(float64(274432)),
					},
					blkioWriteBytes: map[string]*float64{
						"": new(float64(36864)),
					},
					blkioReadReqs: map[string]*float64{
						"": new(float64(7)),
					},
					blkioWriteReqs: map[string]*float64{
						"": new(float64(9)),
					},
				},
				err: false,
			},
		},
	}

	noLogger := noOpLogger

	for _, test := range tests {
		manager, err := NewCgroupManager(test.manager, noLogger)
		require.NoError(t, err)

		// opts
		opts := cgroupOpts{
			collectExtendedMemStats: true,
			collectPSIStats:         true,
			collectRDMAStats:        true,
		}

		c := cgroupCollector{
			cgroupManager: manager,
			opts:          opts,
			hostMemInfo:   map[string]float64{"MemTotal_bytes": float64(123456), "SwapTotal_bytes": float64(1234)},
			logger:        noLogger,
		}

		metrics := c.update([]cgroup{test.expected.cgroup})
		assert.Equal(t, test.expected, metrics[0], test.name)
	}
}

func TestCgroupsV1Metrics(t *testing.T) {
	_, err := CEEMSExporterApp.Parse(
		[]string{
			"--path.cgroupfs", "testdata/sys/fs/cgroup",
			"--collector.cgroups.force-version", "v1",
		},
	)
	require.NoError(t, err)

	tests := []struct {
		name     string
		manager  manager
		expected cgMetric
	}{
		{
			name:    "slurm",
			manager: slurm,
			expected: cgMetric{
				cgroup: cgroup{uuid: "1009249", path: cgroupPath{rel: "/slurm/uid_1000/job_1009248"}},
				cpuMetrics: &cpuMetrics{
					cpuUser:   new(0.39),
					cpuSystem: new(0.45),
					cpuTotal:  new(1.012410966),
					cpus:      new(2000),
				},
				memoryMetrics: &memoryMetrics{
					memoryRSS:   new(1.0407936e+07),
					memoryCache: new(2.1086208e+07),
					memoryUsed:  new(4.0194048e+07),
					memoryTotal: new(2.01362030592e+11),
				},
				extendedMemoryMetrics: &extendedMemoryMetrics{
					memoryFailCount:  new(float64(0)),
					memswUsed:        new(4.032512e+07),
					memswTotal:       new(9.223372036854772e+18),
					memoryShMem:      new(float64(0)),
					memswFailCount:   new(float64(0)),
					memOOMKillsTotal: new(float64(0)),
					memPgMajFaults:   new(float64(33)),
				},
				rdmaMetrics: &rdmaMetrics{
					rdmaHCAHandles: map[string]*float64{"hfi1_0": new(float64(479)), "hfi1_1": new(float64(1479)), "hfi1_2": new(float64(2479))},
					rdmaHCAObjects: map[string]*float64{"hfi1_0": new(float64(340)), "hfi1_1": new(float64(1340)), "hfi1_2": new(float64(2340))},
				},
				err: false,
			},
		},
		{
			name:    "lsf",
			manager: lsf,
			expected: cgMetric{
				cgroup: cgroup{uuid: "1009249", path: cgroupPath{rel: "/lsf/cluster1/job.1009249.35464.1775318445"}},
				cpuMetrics: &cpuMetrics{
					cpuUser:   new(2608.03),
					cpuSystem: new(0.12),
					cpuTotal:  new(2608.072837534),
					cpus:      new(8000),
				},
				memoryMetrics: &memoryMetrics{
					memoryRSS:   new(1.0428416e+07),
					memoryCache: new(float64(0)),
					memoryUsed:  new(1.5867904e+07),
					memoryTotal: new(9.223372036854772e+18),
				},
				extendedMemoryMetrics: &extendedMemoryMetrics{
					memoryFailCount:  new(float64(0)),
					memswUsed:        new(float64(0)),
					memswTotal:       new(float64(0)),
					memoryShMem:      new(float64(0)),
					memswFailCount:   new(float64(0)),
					memOOMKillsTotal: new(float64(0)),
					memPgMajFaults:   new(float64(0)),
				},
				err: false,
			},
		},
		{
			name:    "libvirt",
			manager: libvirt,
			expected: cgMetric{
				cgroup: cgroup{uuid: "instance-00000001", path: cgroupPath{rel: "/machine.slice/machine-qemu\\x2d2\\x2dinstance\\x2d00000001.scope"}},
				cpuMetrics: &cpuMetrics{
					cpuUser:   new(0.39),
					cpuSystem: new(0.45),
					cpuTotal:  new(1.012410966),
					cpus:      new(2000),
				},
				memoryMetrics: &memoryMetrics{
					memoryRSS:   new(1.0407936e+07),
					memoryCache: new(2.1086208e+07),
					memoryUsed:  new(4.0194048e+07),
					memoryTotal: new(2.01362030592e+11),
				},
				extendedMemoryMetrics: &extendedMemoryMetrics{
					memoryFailCount:  new(float64(0)),
					memswUsed:        new(4.032512e+07),
					memswTotal:       new(9.223372036854772e+18),
					memoryShMem:      new(float64(0)),
					memswFailCount:   new(float64(0)),
					memOOMKillsTotal: new(float64(0)),
					memPgMajFaults:   new(float64(33)),
				},
				blkioMetrics: &blkioMetrics{
					blkioReadBytes: map[string]*float64{
						"": new(3.25280768e+08),
					},
					blkioWriteBytes: map[string]*float64{
						"": new(3.088384e+07),
					},
					blkioReadReqs: map[string]*float64{
						"": new(float64(10957)),
					},
					blkioWriteReqs: map[string]*float64{
						"": new(float64(4803)),
					},
				},
				err: false,
			},
		},
		{
			name:    "k8s",
			manager: k8s,
			expected: cgMetric{
				cgroup: cgroup{uuid: "3a61e77f-1538-476b-8231-5af9eed40fdc", path: cgroupPath{rel: "/kubepods/besteffort/pod3a61e77f-1538-476b-8231-5af9eed40fdc"}},
				cpuMetrics: &cpuMetrics{
					cpuUser:   new(1.39),
					cpuSystem: new(1.59),
					cpuTotal:  new(3.686596141),
					cpus:      new(1),
				},
				memoryMetrics: &memoryMetrics{
					memoryRSS:   new(1.2750848e+07),
					memoryCache: new(float64(16384)),
					memoryUsed:  new(2.4354816e+07),
					memoryTotal: new(9.223372036854772e+18),
				},
				extendedMemoryMetrics: &extendedMemoryMetrics{
					memoryFailCount:  new(float64(0)),
					memswUsed:        new(float64(0)),
					memswTotal:       new(float64(0)),
					memoryShMem:      new(float64(0)),
					memswFailCount:   new(float64(0)),
					memOOMKillsTotal: new(float64(0)),
					memPgMajFaults:   new(float64(0)),
				},
				blkioMetrics: &blkioMetrics{
					blkioReadBytes: map[string]*float64{
						"": new(float64(0)),
					},
					blkioWriteBytes: map[string]*float64{
						"": new(float64(0)),
					},
					blkioReadReqs: map[string]*float64{
						"": new(float64(0)),
					},
					blkioWriteReqs: map[string]*float64{
						"": new(float64(0)),
					},
				},
				err: false,
			},
		},
	}

	noLogger := noOpLogger

	for _, test := range tests {
		manager, err := NewCgroupManager(test.manager, noLogger)
		require.NoError(t, err)

		// opts
		opts := cgroupOpts{
			collectExtendedMemStats: true,
			collectPSIStats:         true,
			collectRDMAStats:        true,
		}

		c := cgroupCollector{
			cgroupManager: manager,
			opts:          opts,
			hostMemInfo:   map[string]float64{"MemTotal_bytes": float64(123456), "SwapTotal_bytes": float64(1234)},
			logger:        noLogger,
		}

		metrics := c.update([]cgroup{test.expected.cgroup})
		assert.Equal(t, test.expected, metrics[0], test.name)
	}
}

func TestParseCgroupSubSysIds(t *testing.T) {
	_, err := CEEMSExporterApp.Parse(
		[]string{
			"--path.procfs", "testdata/proc",
		},
	)
	require.NoError(t, err)

	controllers, err := parseCgroupSubSysIds()
	require.NoError(t, err)

	expectedControllers := []cgroupController{
		{
			id:     5,
			idx:    0,
			name:   "cpuset",
			active: true,
		},
		{
			id:     6,
			idx:    1,
			name:   "cpu",
			active: true,
		},
		{
			id:     6,
			idx:    2,
			name:   "cpuacct",
			active: true,
		},
		{
			id:     12,
			idx:    3,
			name:   "blkio",
			active: true,
		},
		{
			id:     7,
			idx:    4,
			name:   "memory",
			active: true,
		},
		{
			id:     11,
			idx:    5,
			name:   "devices",
			active: true,
		},
		{
			id:     2,
			idx:    6,
			name:   "freezer",
			active: true,
		},
		{
			id:     4,
			idx:    7,
			name:   "net_cls",
			active: true,
		},
		{
			id:     3,
			idx:    8,
			name:   "perf_event",
			active: true,
		},
		{
			id:     4,
			idx:    9,
			name:   "net_prio",
			active: true,
		},
		{
			id:     8,
			idx:    10,
			name:   "hugetlb",
			active: true,
		},
		{
			id:     9,
			idx:    11,
			name:   "pids",
			active: true,
		},
		{
			id:     10,
			idx:    12,
			name:   "rdma",
			active: true,
		},
	}

	assert.ElementsMatch(t, expectedControllers, controllers)
}
