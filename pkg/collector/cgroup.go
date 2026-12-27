package collector

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/containerd/cgroups/v3"
	"github.com/containerd/cgroups/v3/cgroup1"
	"github.com/containerd/cgroups/v3/cgroup2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/procfs"
	"github.com/prometheus/procfs/blockdevice"
)

const (
	// Max cgroup subsystems count that is used from BPF side
	// to define a max index for the default controllers on tasks.
	// For further documentation check BPF part.
	cgroupSubSysCount = 15
	genericSubsystem  = "compute"
)

// Shares.
const (
	milliCPUtoCPU = 1000
	sharesPerCPU  = 1024
	minShares     = 2
	maxShares     = 262144
)

// Custom errors.
var (
	errUnknownManager = errors.New("unknown resource manager")
)

type manager int

// Resource Managers.
const (
	_ manager = iota
	slurm
	lsf
	libvirt
	k8s
)

// Resource manager names.
var rmNames = map[manager]string{
	slurm:   "slurm",
	lsf:     "lsf",
	libvirt: "libvirt",
	k8s:     "k8s",
}

// Block IO Op names.
const (
	readOp  = "Read"
	writeOp = "Write"
)

const (
	cpuSubsystem = "cpu,cpuacct"
	netSubsystem = "net_cls,net_prio"
)

// Regular expressions of cgroup paths for SLURM.
// ^.*/(?:(.*?)_)?slurm(?:_(.*?)/)?(?:.*?)/job_([0-9]+)(?:.*$)
// ^.*/slurm(?:_(.*?))?/(?:.*?)/job_([0-9]+)(?:.*$)
/*
	For v1 possibilities are /cpuacct/slurm/uid_1000/job_211
							 /memory/slurm/uid_1000/job_211

	For v2 possibilities are /system.slice/slurmstepd.scope/job_211
							/system.slice/slurmstepd.scope/job_211/step_interactive
							/system.slice/slurmstepd.scope/job_211/step_extern/user/task_0
*/
var (
	slurmCgroupV1PathRegex = regexp.MustCompile("^.*/slurm(?:_(?P<host>.*?)/)?(?:.*?)job_(?P<id>[0-9]+)(?:.*$)")
	slurmCgroupV2PathRegex = regexp.MustCompile("^.*/(?:(?P<host>.*?)_)?slurm(?:.*?)/job_(?P<id>[0-9]+)(?:.*$)")
	slurmIgnoreProcsRegex  = regexp.MustCompile("slurmstepd:(.*)|sleep ([0-9]+)|/bin/bash (.*)/slurm_script")
)

// Regular expressions of cgroup paths for LSF.
// ^.*/(?:(.*?)_)?slurm(?:_(.*?)/)?(?:.*?)/job_([0-9]+)(?:.*$)
// ^.*/slurm(?:_(.*?))?/(?:.*?)/job_([0-9]+)(?:.*$)
/*
	For v1 possibilities are /cpuacct/lsf/cluster_name/job.42.34071.1775289779
							 /memory/lsf/cluster_name/job.42.34071.1775289779
							 /memory/lsf/cluster_name/job.42[2].34071.1775289779 for job arrays

	For v2 possibilities are /lsf/cluster1/job.9.30675.1775295256
							 /lsf/cluster1/job.9.30675.1775295256/leaf
							 /lsf/cluster1/job.9[1].30675.1775295256/leaf for job arrays

	Seems like there are no cgroups for each MPI task created by LSF. At least I am not
	able to find proper settings to get them created

	Ignored processes are of form:

	/usr/share/lsf/10.1/linux3.10-glibc2.17-x86_64/etc/res -d /usr/share/lsf/conf -m dahu-1.grenoble.grid5000.fr /home/usr1/.lsbatch/1775296755.13
	/bin/bash /home/usr1/.lsbatch/1775296755.13
	/bin/bash /home/usr1/.lsbatch/1775296755.13.shell
*/
var (
	lsfCgroupV1PathRegex = regexp.MustCompile(`^.*/lsf/(?:(?P<cluster_name>.*?))/job\.(?P<id>[0-9]+(?:\[[0-9]+\])?)\.(?:(?P<int_id>[0-9]+))\.(?:(?P<ts>[0-9]+))(?:.*$)`)
	lsfCgroupV2PathRegex = regexp.MustCompile(`^.*/lsf/(?:(?P<cluster_name>.*?))/job\.(?P<id>[0-9]+(?:\[[0-9]+\])?)\.(?:(?P<int_id>[0-9]+))\.(?:(?P<ts>[0-9]+))/leaf(?:.*$)`)
	lsfIgnoreProcsRegex  = regexp.MustCompile("(.*)/.lsbatch/(.*)")
)

// Ref: https://libvirt.org/cgroups.html#legacy-cgroups-layout
// Take escaped unicode characters in regex
/*
	For v1 possibilities are /cpuacct/machine.slice/machine-qemu\x2d2\x2dinstance\x2d00000001.scope
							 /memory/machine.slice/machine-qemu\x2d2\x2dinstance\x2d00000001.scope

	For v2 possibilities are /machine.slice/machine-qemu\x2d2\x2dinstance\x2d00000001.scope
							 /machine.slice/machine-qemu\x2d2\x2dinstance\x2d00000001.scope/libvirt

	For non-systemd layouts: machine/qemu-1-instance1.libvirt-qemu
*/
var (
	libvirtCgroupPathRegex = regexp.MustCompile("^.*/(?:.+?)qemu-(?:[0-9]+)-(?P<id>instance-[0-9a-f]+)(?:.*$)")
)

// Ref: https://linuxera.org/cpu-memory-management-kubernetes-cgroupsv2/
// https://regex101.com/r/2RksNL/1
/*
	For v1 possibilities are /cpuacct/kubepods/pod5ba385ca-b6e6-4246-bd66-d48d429dbc12
							 /cpuacct/kubepods/besteffort/pod5ba385ca-b6e6-4246-bd66-d48d429dbc12
							 /cpuacct/kubepods/burstable/pod5ba385ca-b6e6-4246-bd66-d48d429dbc12
							 /memory/kubepods/pod5ba385ca-b6e6-4246-bd66-d48d429dbc12
							 /memory/kubepods/besteffort/pod5ba385ca-b6e6-4246-bd66-d48d429dbc12
							 /memory/kubepods/burstable/pod5ba385ca-b6e6-4246-bd66-d48d429dbc12

	For v2 possibilities are /kubepods/pod5ba385ca-b6e6-4246-bd66-d48d429dbc12
							 /kubepods/besteffort/pod5ba385ca-b6e6-4246-bd66-d48d429dbc12
							 /kubepods/burstable/pod5ba385ca-b6e6-4246-bd66-d48d429dbc12

	For systemd driver
	For v1 possibilities are /cpuacct/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod2fc932ce_fdcc_454b_97bd_aadfdeb4c340.slice/cri-containerd-aaefb9d8feed2d453b543f6d928cede7a4dbefa6a0ae7c9b990dd234c56e93b9.scope
	For v2 possibilities are /kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod2fc932ce_fdcc_454b_97bd_aadfdeb4c340.slice/cri-containerd-aaefb9d8feed2d453b543f6d928cede7a4dbefa6a0ae7c9b990dd234c56e93b9.scope
*/
var (
	k8sCgroupPathRegex = regexp.MustCompile("^.*/kubepods(?:.*)pod(?P<id>[0-9a-z-_]+)(?:.*$)")
)

// CLI options.
var (
	activeController = CEEMSExporterApp.Flag(
		"collector.cgroups.active-subsystem",
		"Active subsystem for cgroups v1.",
	).Default("cpuacct").String()

	// Hidden opts for e2e and unit tests.
	forceCgroupsVersion = CEEMSExporterApp.Flag(
		"collector.cgroups.force-version",
		"Set cgroups version manually. Used only for testing.",
	).Hidden().Enum("v1", "v2")
)

// resolveSubsystem returns the resolved cgroups v1 subsystem.
func resolveSubsystem(subsystem string) string {
	switch subsystem {
	case "cpuacct":
		return cpuSubsystem
	case "cpu":
		return cpuSubsystem
	case "net_cls":
		return netSubsystem
	case "net_prio":
		return netSubsystem
	default:
		return subsystem
	}
}

type cgroupPath struct {
	abs, rel string
}

// String implements stringer interface of the struct.
func (c *cgroupPath) String() string {
	return c.abs
}

type cgroup struct {
	id       string
	uuid     string // uuid is the identifier known to user whereas id is identifier used by resource manager internally
	hostname string
	procs    []procfs.Proc
	path     cgroupPath
	children []cgroupPath // All the children under this root cgroup
	ncpus    int          // Used only for LSF where jobs without any affinity defined will have cpuset to ALL cpus
}

// String implements stringer interface of the struct.
func (c *cgroup) String() string {
	return fmt.Sprintf(
		"id: %s path: %s num_procs: %d num_children: %d",
		c.id,
		c.path,
		len(c.procs),
		len(c.children),
	)
}

// cgroupManager is the container that have cgroup information of resource manager.
type cgroupManager struct {
	logger           *slog.Logger
	fs               procfs.FS
	id               manager           // cgroup manager ID
	mode             cgroups.CGMode    // cgroups mode: unified, legacy, hybrid
	root             string            // cgroups root
	slices           []string          // Slice(s) under which cgroups are managed eg system.slice, machine.slice
	scopes           []string          // Scope(s) under which cgroups are managed eg slurmstepd.scope, machine-qemu\x2d1\x2dvm1.scope
	activeController string            // Active controller for cgroups v1
	mountPoints      []string          // Path(s) under which resource manager creates cgroups
	name             string            // cgroup manager name
	idRegex          *regexp.Regexp    // Regular expression to capture cgroup ID set by resource manager
	isChild          func(string) bool // Function to identify child cgroup paths. Function must return true if cgroup is a child to root cgroup
	ignoreProc       func(string) bool // Function to filter processes in cgroup based on cmdline. Function must return true if process must be ignored
	nonSystemdLayout bool              // Libvirt collector only. Whether Libvirt is using a non-systemd cgroup layout
}

// NewCgroupManager returns an instance of cgroupManager based on resource manager.
func NewCgroupManager(name manager, logger *slog.Logger) (*cgroupManager, error) {
	// Instantiate a new Proc FS
	fs, err := procfs.NewFS(*procfsPath)
	if err != nil {
		logger.Error("Unable to open procfs", "path", *procfsPath, "err", err)

		return nil, err
	}

	var manager *cgroupManager

	switch name {
	/*
		When SLURM is compiled with --enable-multiple-slurmd flag, SLURM
		will create cgroup directories with nodename in it. This nodename
		is the nodename declared in SLURM conf. Effectively this is to run
		multiple "virtual" hosts within a single physical host.

		In this case there will be multiple cgroup directories on each host
		and we need to account for them. The name of cgroup directories is
		created differently for v1 and v2.

		In the case of v1, it will /slurm_{nodename}/cpuacct/
		In the case of v2, it will be /system.slice/{nodename}_slurmstepd.scope/

		We discover all the cgroup directories and add them to either slice or scope
		depending on the version of cgroup. This way we discover cgroups from different
		cgroup directories and we add a "special" label `cgrouphostname` in the metrics.

		References:
		https://github.com/SchedMD/slurm/blob/a5b7de91e64fb0206890361fcb0aed5bce08d41e/src/interfaces/cgroup.c#L173-L177
		https://github.com/SchedMD/slurm/blob/a5b7de91e64fb0206890361fcb0aed5bce08d41e/src/plugins/cgroup/v2/cgroup_v2.c#L407-L416
		https://github.com/SchedMD/slurm/blob/a5b7de91e64fb0206890361fcb0aed5bce08d41e/src/plugins/cgroup/v1/xcgroup.c#L365-L373
		https://github.com/SchedMD/slurm/blob/a5b7de91e64fb0206890361fcb0aed5bce08d41e/src/common/read_config.c#L5574-L5581
		https://slurm.schedmd.com/cgroup_v2.html#slurmd_startup
	*/
	case slurm:
		if (*forceCgroupsVersion == "" && cgroups.Mode() == cgroups.Unified) || *forceCgroupsVersion == "v2" {
			// Discover all cgroup roots
			scopes, err := lookupCgroupRoots(filepath.Join(*cgroupfsPath, "system.slice"), "slurmstepd.scope")
			if err != nil {
				logger.Error("Failed to discover cgroup roots", "err", err)

				return nil, err
			}

			manager = &cgroupManager{
				logger:  logger,
				fs:      fs,
				mode:    cgroups.Unified,
				root:    *cgroupfsPath,
				idRegex: slurmCgroupV2PathRegex,
				slices:  []string{"system.slice"},
				scopes:  scopes,
			}
		} else {
			var mode cgroups.CGMode
			if *forceCgroupsVersion == "v1" {
				mode = cgroups.Legacy
			} else {
				mode = cgroups.Mode()
			}

			// Resolve subsystem
			activeSubsystem := resolveSubsystem(*activeController)

			// Discover all cgroup roots
			slices, err := lookupCgroupRoots(filepath.Join(*cgroupfsPath, activeSubsystem), "slurm")
			if err != nil {
				logger.Error("Failed to discover cgroup roots", "err", err)

				return nil, err
			}

			manager = &cgroupManager{
				logger:           logger,
				fs:               fs,
				mode:             mode,
				root:             *cgroupfsPath,
				idRegex:          slurmCgroupV1PathRegex,
				activeController: activeSubsystem,
				slices:           slices,
			}
		}

		// Add manager field
		manager.id = name
		manager.name = rmNames[name]

		// Identify child cgroup
		manager.isChild = func(p string) bool {
			return strings.Contains(p, "/step_")
		}
		manager.ignoreProc = func(p string) bool {
			return slurmIgnoreProcsRegex.MatchString(p)
		}

		// Set mountpoints
		manager.setMountPoints()

		return manager, nil

	case lsf:
		if (*forceCgroupsVersion == "" && cgroups.Mode() == cgroups.Unified) || *forceCgroupsVersion == "v2" {
			manager = &cgroupManager{
				logger:  logger,
				fs:      fs,
				mode:    cgroups.Unified,
				root:    *cgroupfsPath,
				idRegex: lsfCgroupV2PathRegex,
				slices:  []string{"lsf"},
			}
		} else {
			var mode cgroups.CGMode
			if *forceCgroupsVersion == "v1" {
				mode = cgroups.Legacy
			} else {
				mode = cgroups.Mode()
			}

			// Resolve subsystem
			activeSubsystem := resolveSubsystem(*activeController)

			manager = &cgroupManager{
				logger:           logger,
				fs:               fs,
				mode:             mode,
				root:             *cgroupfsPath,
				idRegex:          lsfCgroupV1PathRegex,
				activeController: activeSubsystem,
				slices:           []string{"lsf"},
			}
		}

		// Add manager field
		manager.id = name
		manager.name = rmNames[name]

		// Seems like NVIDIA MPS is enabled, it creates a child cgroup to
		// manage MPS process. It is created under job-mps-service folder,
		manager.isChild = func(p string) bool {
			return strings.Contains(p, "/job-mps-service")
		}
		manager.ignoreProc = func(p string) bool {
			return lsfIgnoreProcsRegex.MatchString(p)
		}

		// Set mountpoints
		manager.setMountPoints()

		return manager, nil

	case libvirt:
		if (*forceCgroupsVersion == "" && cgroups.Mode() == cgroups.Unified) || *forceCgroupsVersion == "v2" {
			manager = &cgroupManager{
				logger: logger,
				fs:     fs,
				mode:   cgroups.Unified,
				root:   *cgroupfsPath,
			}
		} else {
			var mode cgroups.CGMode
			if *forceCgroupsVersion == "v1" {
				mode = cgroups.Legacy
			} else {
				mode = cgroups.Mode()
			}

			// Resolve subsystem
			activeSubsystem := resolveSubsystem(*activeController)

			manager = &cgroupManager{
				logger:           logger,
				fs:               fs,
				mode:             mode,
				root:             *cgroupfsPath,
				activeController: activeSubsystem,
			}
		}

		// Discover cgroup layout depending on if nova-libvirt uses systemd
		var slicesPrefix string

		switch manager.mode { //nolint: exhaustive
		case cgroups.Unified:
			slicesPrefix = *cgroupfsPath
		default:
			slicesPrefix = filepath.Join(*cgroupfsPath, manager.activeController)
		}

		for _, slice := range []string{"machine", "machine.slice"} {
			_, err := os.Stat(filepath.Join(slicesPrefix, slice))
			if err == nil {
				manager.slices = append(manager.slices, slice)

				if slice == "machine" {
					logger.Debug("Non systemd cgroup layout detected")

					manager.nonSystemdLayout = true
				}

				break // This should be fine as there will atmost one of machine or machine.slice exist at any given time
			}
		}

		// Add manager field
		manager.id = name
		manager.name = rmNames[name]

		// Add path regex
		manager.idRegex = libvirtCgroupPathRegex

		// Identify child cgroup
		// In cgroups v1 or on a non-systemd host, all the child cgroups like emulator, vcpu* are flat whereas
		// in v2 they are all inside libvirt child
		manager.isChild = func(p string) bool {
			return strings.Contains(p, "/libvirt") || strings.Contains(p, "/emulator") || strings.Contains(p, "/vcpu")
		}
		manager.ignoreProc = func(p string) bool {
			return false
		}

		// Set mountpoint
		manager.setMountPoints()

		return manager, nil

	/*
		For k8s, there are two different cgroup drivers possible: systemd and cgroupfs

		Depending on the driver used, the cgroup paths will be different. For
		cgroupfs drivers, cgroups will be created at

		/kubepods/pod5ba385ca-b6e6-4246-bd66-d48d429dbc12

		where as for systemd driver, cgroups will be created at

		/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod2fc932ce_fdcc_454b_97bd_aadfdeb4c340.slice

		As of 2025, k8s advise to use systemd driver for the distros supporting
		cgroups v2. However, the default for kubelet and containerd is still cgroupfs

		If we configure kubelet to use systemd driver and containerd with cgroupfs driver,
		containerd starts to create container cgroups in `/system.slice` outside of `/kubelet.slice`
		and this can have all sorts of issues. If we find the current host is in this situation,
		we should warn the users. Moreover, if we end up in this situtation, we will not be able
		to get cgroup metrics of pods as pod cgroups will be empty!!

		References:
		https://github.com/kubernetes/kubernetes/blob/f007012f5fe49e40ae0596cf463a8e7b247b3357/pkg/kubelet/stats/cri_stats_provider.go#L952-L967
		https://kubernetes.io/docs/tasks/administer-cluster/kubeadm/configure-cgroup-driver/
		https://gjhenrique.com/cgroups-k8s/
	*/
	case k8s:
		var activeSubsystem string

		if (*forceCgroupsVersion == "" && cgroups.Mode() == cgroups.Unified) || *forceCgroupsVersion == "v2" {
			manager = &cgroupManager{
				logger: logger,
				fs:     fs,
				mode:   cgroups.Unified,
				root:   *cgroupfsPath,
			}
		} else {
			var mode cgroups.CGMode
			if *forceCgroupsVersion == "v1" {
				mode = cgroups.Legacy
			} else {
				mode = cgroups.Mode()
			}

			// Resolve subsystem
			activeSubsystem = resolveSubsystem(*activeController)

			manager = &cgroupManager{
				logger:           logger,
				fs:               fs,
				mode:             mode,
				root:             *cgroupfsPath,
				activeController: activeSubsystem,
			}
		}

		// Discover all cgroup slices depending on the driver used
		for _, slice := range []string{"kubepods", "kubepods.slice"} {
			_, err := os.Stat(filepath.Join(*cgroupfsPath, activeSubsystem, slice))
			if err == nil {
				manager.slices = append(manager.slices, slice)
			}
		}

		// If both kubepods and kubepods.slice are found, it means the node
		// has changed from one cgroup driver to another and there has not been
		// a reboot after the modification. This isnt a good idea and warn about it
		if len(manager.slices) == 2 {
			logger.Warn(
				"Both kubepods and kubepods.slice found in cgroup FS. This happens when cgroup driver of " +
					"kubelet has been modified. To remove obselete cgroup folder, consider rebooting the node",
			)

			// In this scenario, verify if there are cgroups formed under `/system.slice`. This
			// happens when cgroup driver on containerd does not match with the one of kubelet.
			matches, err := filepath.Glob(filepath.Join(*cgroupfsPath, activeSubsystem, "/system.slice/kubepods*"))
			if err == nil && len(matches) > 0 {
				logger.Warn(
					"Containerd creating container cgroups in /system.slice instead of /kubepods.slice. " +
						"This happens when cgroup driver of containerd does not match with that of kubelet and this can have " +
						"undesirable effects. Consider using same cgroup driver for both kubelet and containerd",
				)
			}
		}

		// Add manager field
		manager.id = name
		manager.name = rmNames[name]

		// Add path regex
		manager.idRegex = k8sCgroupPathRegex

		// Identify child cgroup
		manager.isChild = func(p string) bool {
			// With systemd driver, every path with cri-containerd is a child
			if strings.Contains(p, "/cri-containerd") {
				return true
			}

			// With cgroupfs driver, we check the base name of path and if it does not
			// contain pod, it is a child
			return !strings.Contains(filepath.Base(p), "pod")
		}
		manager.ignoreProc = func(p string) bool {
			return false
		}

		// Set mountpoint
		manager.setMountPoints()

		return manager, nil

	default:
		return nil, errUnknownManager
	}
}

// String implements stringer interface of the struct.
func (c *cgroupManager) String() string {
	var mode string
	switch c.mode { //nolint: exhaustive
	case cgroups.Legacy:
		mode = "v1/legacy"
	case cgroups.Hybrid:
		mode = "hybrid"
	case cgroups.Unified:
		mode = "v2/unified"
	default:
		mode = "unknown"
	}

	return fmt.Sprintf(
		"mode: %s manager: %s  root: %s slice(s): %s scope(s): %s mount(s): %s",
		mode,
		c.name,
		c.root,
		strings.Join(c.slices, ","),
		strings.Join(c.scopes, ","),
		strings.Join(c.mountPoints, ","),
	)
}

// setMountPoints discover mount points for the current manager.
func (c *cgroupManager) setMountPoints() {
	switch c.id {
	case slurm:
		switch c.mode { //nolint: exhaustive
		case cgroups.Unified:
			// /sys/fs/cgroup/system.slice/slurmstepd.scope
			// /sys/fs/cgroup/system.slice/node0_slurmstepd.scope
			for _, slice := range c.slices {
				for _, scope := range c.scopes {
					c.mountPoints = append(c.mountPoints, filepath.Join(c.root, slice, scope))
				}
			}
		default:
			// /sys/fs/cgroup/cpuacct/slurm
			for _, slice := range c.slices {
				c.mountPoints = append(c.mountPoints, filepath.Join(c.root, c.activeController, slice))
			}

			// For cgroups v1 we need to shift root to /sys/fs/cgroup/cpuacct
			c.root = filepath.Join(c.root, c.activeController)
		}
	case lsf:
		switch c.mode { //nolint: exhaustive
		case cgroups.Unified:
			// /sys/fs/cgroup/lsf
			for _, slice := range c.slices {
				c.mountPoints = append(c.mountPoints, filepath.Join(c.root, slice))
			}
		default:
			// /sys/fs/cgroup/cpuacct/lsf
			for _, slice := range c.slices {
				c.mountPoints = append(c.mountPoints, filepath.Join(c.root, c.activeController, slice))
			}

			// For cgroups v1 we need to shift root to /sys/fs/cgroup/cpuacct
			c.root = filepath.Join(c.root, c.activeController)
		}
	case libvirt:
		switch c.mode { //nolint: exhaustive
		case cgroups.Unified:
			// /sys/fs/cgroup/machine.slice
			for _, slice := range c.slices {
				c.mountPoints = append(c.mountPoints, filepath.Join(c.root, slice))
			}
		default:
			// /sys/fs/cgroup/cpuacct/machine.slice
			for _, slice := range c.slices {
				c.mountPoints = append(c.mountPoints, filepath.Join(c.root, c.activeController, slice))
			}

			// For cgroups v1 we need to shift root to /sys/fs/cgroup/cpuacct
			c.root = filepath.Join(c.root, c.activeController)
		}
	case k8s:
		switch c.mode { //nolint: exhaustive
		case cgroups.Unified:
			// /sys/fs/cgroup/kubepods
			for _, slice := range c.slices {
				c.mountPoints = append(c.mountPoints, filepath.Join(c.root, slice))
			}
		default:
			// /sys/fs/cgroup/cpuacct/kubepods
			for _, slice := range c.slices {
				c.mountPoints = append(c.mountPoints, filepath.Join(c.root, c.activeController, slice))
			}

			// For cgroups v1 we need to shift root to /sys/fs/cgroup/cpuacct
			c.root = filepath.Join(c.root, c.activeController)
		}
	default:
		c.mountPoints = []string{c.root}
	}
}

// discover finds all the active cgroups in the given mountpoint.
func (c *cgroupManager) discover() ([]cgroup, error) {
	var cgroups []cgroup

	cgroupProcs := make(map[string][]procfs.Proc)

	cgroupChildren := make(map[string][]cgroupPath)

	// Walk through all cgroups and get cgroup paths
	// https://goplay.tools/snippet/coVDkIozuhg
	for _, mountPoint := range c.mountPoints {
		err := filepath.WalkDir(mountPoint, func(p string, info fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if !info.IsDir() {
				return nil
			}

			rel, err := filepath.Rel(c.root, p)
			if err != nil {
				c.logger.Error("Failed to resolve relative path for cgroup", "path", p, "err", err)

				return nil
			}

			rel = "/" + rel

			sanitizedPath, err := unescapeString(p)
			if err != nil {
				c.logger.Error("Failed to sanitize cgroup path", "path", p, "err", err)

				return nil
			}

			matches := c.idRegex.FindStringSubmatch(sanitizedPath)
			if len(matches) < 2 {
				return nil
			}

			captureGrps := make(map[string]string)

			for i, name := range c.idRegex.SubexpNames() {
				if i != 0 && name != "" {
					captureGrps[name] = matches[i]
				}
			}

			id := strings.TrimSpace(captureGrps["id"])
			if id == "" {
				c.logger.Error("Empty cgroup ID", "path", p)

				return nil
			}

			id = strings.ReplaceAll(id, "_", "-")

			vhost := strings.TrimSpace(captureGrps["host"])

			data, err := os.ReadFile(filepath.Join(p, "cgroup.procs"))
			if err == nil {
				scanner := bufio.NewScanner(bytes.NewReader(data))
				for scanner.Scan() {
					pid, err := strconv.ParseInt(scanner.Text(), 10, 0)
					if err == nil {
						proc, err := c.fs.Proc(int(pid))
						if err == nil {
							cgroupProcs[id] = append(cgroupProcs[id], proc)
						}
					}
				}
			}

			if c.isChild(p) {
				cgroupChildren[id] = append(cgroupChildren[id], cgroupPath{abs: sanitizedPath, rel: rel})

				return nil
			}

			cgrp := cgroup{
				id:       id,
				uuid:     id,
				path:     cgroupPath{abs: sanitizedPath, rel: rel},
				hostname: vhost,
			}

			cgroups = append(cgroups, cgrp)
			cgroupChildren[id] = append(cgroupChildren[id], cgroupPath{abs: sanitizedPath, rel: rel})

			return nil
		})
		if err != nil {
			c.logger.Error("Error walking cgroup subsystem", "path", mountPoint, "err", err)

			return nil, err
		}
	}

	// Merge cgroupProcs and cgroupChildren with cgroups slice
	for icgrp := range cgroups {
		if procs, ok := cgroupProcs[cgroups[icgrp].id]; ok {
			cgroups[icgrp].procs = procs
		}

		if children, ok := cgroupChildren[cgroups[icgrp].id]; ok {
			cgroups[icgrp].children = children
		}
	}

	return cgroups, nil
}

type cpuMetrics struct {
	cpuUser   *float64
	cpuSystem *float64
	cpuTotal  *float64
	cpus      *int
}

type memoryMetrics struct {
	memoryRSS   *float64
	memoryCache *float64
	memoryUsed  *float64
	memoryTotal *float64
}

type extendedMemoryMetrics struct {
	memswUsed             *float64
	memswTotal            *float64
	memswFailCount        *float64
	memoryFailCount       *float64
	memoryShMem           *float64
	memOOMKillsTotal      *float64
	memPgMajFaults        *float64
	memWorksetRefaultFile *float64
	memWorksetRefaultAnon *float64
}

type psiMetrics struct {
	cpuPressure    *float64
	memoryPressure *float64
	blkioPressure  *float64
}

type blkioMetrics struct {
	blkioReadBytes  map[string]*float64
	blkioWriteBytes map[string]*float64
	blkioReadReqs   map[string]*float64
	blkioWriteReqs  map[string]*float64
}

type rdmaMetrics struct {
	rdmaHCAHandles map[string]*float64
	rdmaHCAObjects map[string]*float64
}

// cgMetric contains metrics returned by cgroup.
type cgMetric struct {
	cgroup                cgroup
	cpuMetrics            *cpuMetrics
	memoryMetrics         *memoryMetrics
	extendedMemoryMetrics *extendedMemoryMetrics
	blkioMetrics          *blkioMetrics
	rdmaMetrics           *rdmaMetrics
	psiMetrics            *psiMetrics
	err                   bool
}

// cgroupCollector collects cgroup metrics for different resource managers.
type cgroupCollector struct {
	logger                       *slog.Logger
	cgroupManager                *cgroupManager
	opts                         cgroupOpts
	hostname                     string
	hostMemInfo                  map[string]float64
	blockDevices                 map[string]string
	numCgs                       *prometheus.Desc
	cgCPUUser                    *prometheus.Desc
	cgCPUSystem                  *prometheus.Desc
	cgCPUs                       *prometheus.Desc
	cgCPUPressure                *prometheus.Desc
	cgMemoryRSS                  *prometheus.Desc
	cgMemoryCache                *prometheus.Desc
	cgMemoryShmem                *prometheus.Desc
	cgMemoryUsed                 *prometheus.Desc
	cgMemoryTotal                *prometheus.Desc
	cgMemoryFailCount            *prometheus.Desc
	cgMemswUsed                  *prometheus.Desc
	cgMemswTotal                 *prometheus.Desc
	cgMemswFailCount             *prometheus.Desc
	cgMemOOMKillsTotal           *prometheus.Desc
	cgMemPgMajFaultsTotal        *prometheus.Desc
	cgMemWorksetRefaultFileTotal *prometheus.Desc
	cgMemWorksetRefaultAnonTotal *prometheus.Desc
	cgMemoryPressure             *prometheus.Desc
	cgBlkioReadBytes             *prometheus.Desc
	cgBlkioWriteBytes            *prometheus.Desc
	cgBlkioReadReqs              *prometheus.Desc
	cgBlkioWriteReqs             *prometheus.Desc
	cgBlkioPressure              *prometheus.Desc
	cgRDMAHCAHandles             *prometheus.Desc
	cgRDMAHCAObjects             *prometheus.Desc
	cgGPUFlag                    *prometheus.Desc
	cgGPUNumSMs                  *prometheus.Desc
	collectError                 *prometheus.Desc
}

type cgroupOpts struct {
	collectExtendedMemStats bool
	collectBlockIOStats     bool
	collectPSIStats         bool
	collectRDMAStats        bool
}

// NewCgroupCollector returns a new cgroupCollector exposing a summary of cgroups.
func NewCgroupCollector(logger *slog.Logger, cgManager *cgroupManager, opts cgroupOpts) (*cgroupCollector, error) {
	// Get total memory of host
	hostMemInfo := make(map[string]float64)

	file, err := os.Open(procFilePath("meminfo"))
	if err == nil {
		memInfo, err := parseMemInfo(file)
		if err == nil {
			hostMemInfo = memInfo
		}
	} else {
		logger.Error("Failed to get total memory of the host", "err", err)
	}

	defer file.Close()

	// Read block IO stats just to get block devices info.
	// We construct a map from major:minor to device name using this info
	blockDevices := make(map[string]string)

	blockdevice, err := blockdevice.NewFS(*procfsPath, *sysPath)
	if err == nil {
		stats, err := blockdevice.ProcDiskstats()
		if err == nil {
			for _, s := range stats {
				blockDevices[fmt.Sprintf("%d:%d", s.MajorNumber, s.MinorNumber)] = s.DeviceName
			}
		} else {
			logger.Error("Failed to get stats of block devices on the host", "err", err)
		}
	} else {
		logger.Error("Failed to get list of block devices on the host", "err", err)
	}

	return &cgroupCollector{
		logger:        logger,
		cgroupManager: cgManager,
		opts:          opts,
		hostMemInfo:   hostMemInfo,
		hostname:      hostname,
		blockDevices:  blockDevices,
		numCgs: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "units"),
			"Total number of jobs",
			[]string{"manager", "hostname"},
			nil,
		),
		cgCPUUser: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_cpu_user_seconds_total"),
			"Total job CPU user seconds",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgCPUSystem: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_cpu_system_seconds_total"),
			"Total job CPU system seconds",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgCPUs: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_cpus"),
			"Total number of job CPUs",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgCPUPressure: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_cpu_psi_seconds"),
			"Total CPU PSI in seconds",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemoryRSS: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_rss_bytes"),
			"Memory RSS used in bytes",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemoryCache: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_cache_bytes"),
			"Memory cache used in bytes",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemoryShmem: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_shmem_bytes"),
			"Memory used by shared memory (shmem) and tmpfs filesystems",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemoryUsed: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_used_bytes"),
			"Memory used in bytes",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemoryTotal: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_total_bytes"),
			"Memory total in bytes",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemoryFailCount: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_fail_count"),
			"Memory fail count",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemswUsed: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memsw_used_bytes"),
			"Swap used in bytes",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemswTotal: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memsw_total_bytes"),
			"Swap total in bytes",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemswFailCount: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memsw_fail_count"),
			"Swap fail count",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemOOMKillsTotal: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_oom_kills_count"),
			"Processes terminated by the kernel Out-Of-Memory (OOM) killer count",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemPgMajFaultsTotal: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_pgmajfault_count"),
			"Total number of major page faults requiring disk I/O",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemWorksetRefaultAnonTotal: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_refault_anon_count"),
			"Total number of previously swapped-out anonymous pages faulted back into memory.",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemWorksetRefaultFileTotal: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_refault_file_count"),
			"Total number of previously evicted file-backed pages faulted back into memory",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgMemoryPressure: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_memory_psi_seconds"),
			"Total memory PSI in seconds",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
		cgBlkioReadBytes: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_blkio_read_total_bytes"),
			"Total block IO read bytes",
			[]string{"manager", "hostname", "cgrouphostname", "uuid", "device"},
			nil,
		),
		cgBlkioWriteBytes: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_blkio_write_total_bytes"),
			"Total block IO write bytes",
			[]string{"manager", "hostname", "cgrouphostname", "uuid", "device"},
			nil,
		),
		cgBlkioReadReqs: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_blkio_read_total_requests"),
			"Total block IO read requests",
			[]string{"manager", "hostname", "cgrouphostname", "uuid", "device"},
			nil,
		),
		cgBlkioWriteReqs: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_blkio_write_total_requests"),
			"Total block IO write requests",
			[]string{"manager", "hostname", "cgrouphostname", "uuid", "device"},
			nil,
		),
		cgBlkioPressure: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_blkio_psi_seconds"),
			"Total block IO PSI in seconds",
			[]string{"manager", "hostname", "cgrouphostname", "uuid", "device"},
			nil,
		),
		cgRDMAHCAHandles: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_rdma_hca_handles"),
			"Current number of RDMA HCA handles",
			[]string{"manager", "hostname", "cgrouphostname", "uuid", "device"},
			nil,
		),
		cgRDMAHCAObjects: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_rdma_hca_objects"),
			"Current number of RDMA HCA objects",
			[]string{"manager", "hostname", "cgrouphostname", "uuid", "device"},
			nil,
		),
		cgGPUFlag: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_gpu_index_flag"),
			"A value > 0 indicates the compute unit using current GPU",
			[]string{"manager", "hostname", "cgrouphostname", "uuid", "index", "hindex", "gpuuuid", "gpuiid"},
			nil,
		),
		cgGPUNumSMs: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "unit_gpu_sm_count"),
			"Number of SMs/CUs in the GPU instance",
			[]string{"manager", "hostname", "cgrouphostname", "uuid", "index", "hindex", "gpuuuid", "gpuiid"},
			nil,
		),
		collectError: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, genericSubsystem, "collect_error"),
			"Indicates collection error, 0=no error, 1=error",
			[]string{"manager", "hostname", "cgrouphostname", "uuid"},
			nil,
		),
	}, nil
}

// Update updates cgroup metrics on given channel.
func (c *cgroupCollector) Update(ch chan<- prometheus.Metric, cgroups []cgroup, gpuSMI *GPUSMI) error {
	// Fetch metrics
	metrics := c.update(cgroups)

	emit := func(desc *prometheus.Desc, valType prometheus.ValueType, val *float64, labels ...string) {
		if val == nil {
			return
		}

		ch <- prometheus.MustNewConstMetric(desc, valType, *val, labels...)
	}

	// First send num jobs on the current host
	ch <- prometheus.MustNewConstMetric(c.numCgs, prometheus.GaugeValue, float64(len(metrics)), c.cgroupManager.name, c.hostname)

	// Send metrics of each cgroup
	for _, m := range metrics {
		if m.err {
			emit(c.collectError, prometheus.GaugeValue, new(float64(1)), c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)
		}

		// CPU stats
		if m.cpuMetrics != nil {
			emit(c.cgCPUUser, prometheus.CounterValue, m.cpuMetrics.cpuUser, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgCPUSystem, prometheus.CounterValue, m.cpuMetrics.cpuSystem, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgCPUs, prometheus.GaugeValue, new(float64(*m.cpuMetrics.cpus)/milliCPUtoCPU), c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)
		}

		// Memory stats
		if m.memoryMetrics != nil {
			emit(c.cgMemoryRSS, prometheus.GaugeValue, m.memoryMetrics.memoryRSS, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemoryCache, prometheus.GaugeValue, m.memoryMetrics.memoryCache, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemoryUsed, prometheus.GaugeValue, m.memoryMetrics.memoryUsed, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemoryTotal, prometheus.GaugeValue, m.memoryMetrics.memoryTotal, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)
		}

		// Extended memory stats
		if c.opts.collectExtendedMemStats && m.extendedMemoryMetrics != nil {
			emit(c.cgMemoryFailCount, prometheus.GaugeValue, m.extendedMemoryMetrics.memoryFailCount, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemoryShmem, prometheus.GaugeValue, m.extendedMemoryMetrics.memoryShMem, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemswUsed, prometheus.GaugeValue, m.extendedMemoryMetrics.memswUsed, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemswTotal, prometheus.GaugeValue, m.extendedMemoryMetrics.memswTotal, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemswFailCount, prometheus.GaugeValue, m.extendedMemoryMetrics.memswFailCount, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemOOMKillsTotal, prometheus.GaugeValue, m.extendedMemoryMetrics.memOOMKillsTotal, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemPgMajFaultsTotal, prometheus.GaugeValue, m.extendedMemoryMetrics.memPgMajFaults, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemWorksetRefaultAnonTotal, prometheus.GaugeValue, m.extendedMemoryMetrics.memWorksetRefaultAnon, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemWorksetRefaultFileTotal, prometheus.GaugeValue, m.extendedMemoryMetrics.memWorksetRefaultFile, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)
		}

		// Block IO stats
		if c.opts.collectBlockIOStats && m.blkioMetrics != nil {
			for device := range m.blkioMetrics.blkioReadBytes {
				emit(c.cgBlkioReadBytes, prometheus.GaugeValue, m.blkioMetrics.blkioReadBytes[device], c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid, device)

				emit(c.cgBlkioWriteBytes, prometheus.GaugeValue, m.blkioMetrics.blkioWriteBytes[device], c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid, device)

				emit(c.cgBlkioReadReqs, prometheus.GaugeValue, m.blkioMetrics.blkioReadReqs[device], c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid, device)

				emit(c.cgBlkioWriteReqs, prometheus.GaugeValue, m.blkioMetrics.blkioWriteReqs[device], c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid, device)
			}
		}

		// PSI stats
		// Export values only if enabled and they are enabled on kernel as well
		if c.opts.collectPSIStats && m.psiMetrics != nil {
			emit(c.cgCPUPressure, prometheus.GaugeValue, m.psiMetrics.cpuPressure, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemoryPressure, prometheus.GaugeValue, m.psiMetrics.memoryPressure, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)

			emit(c.cgMemoryPressure, prometheus.GaugeValue, m.psiMetrics.blkioPressure, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid)
		}

		// RDMA stats
		if c.opts.collectRDMAStats && m.rdmaMetrics != nil {
			for device, handles := range m.rdmaMetrics.rdmaHCAHandles {
				emit(c.cgRDMAHCAHandles, prometheus.GaugeValue, handles, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid, device)
			}

			for device, objects := range m.rdmaMetrics.rdmaHCAObjects {
				emit(c.cgRDMAHCAObjects, prometheus.GaugeValue, objects, c.cgroupManager.name, c.hostname, m.cgroup.hostname, m.cgroup.uuid, device)
			}
		}
	}

	// Update device mapper metrics
	if len(gpuSMI.Devices) > 0 {
		c.updateDeviceMappers(ch, gpuSMI)
	}

	return nil
}

// Stop releases any system resources held by collector.
func (c *cgroupCollector) Stop(_ context.Context) error {
	c.logger.Debug("Stopping", "sub_collector", "cgroup")

	return nil
}

// updateDeviceMappers updates the device mapper metrics.
func (c *cgroupCollector) updateDeviceMappers(ch chan<- prometheus.Metric, gpuSMI *GPUSMI) {
	for _, gpu := range gpuSMI.Devices {
		// Update mappers for physical GPUs
		for _, unit := range gpu.ComputeUnits {
			// If sharing is available, estimate coefficient
			value := 1.0
			if gpu.CurrentShares > 0 && unit.NumShares > 0 {
				value = float64(unit.NumShares) / float64(gpu.CurrentShares)
			}

			ch <- prometheus.MustNewConstMetric(
				c.cgGPUFlag,
				prometheus.GaugeValue,
				value,
				c.cgroupManager.name,
				c.hostname,
				unit.Hostname,
				unit.UUID,
				gpu.Index,
				fmt.Sprintf("%s/gpu-%s", c.hostname, gpu.Index),
				gpu.UUID,
				"",
			)

			// Export number of SMs/CUs as well
			// Currently we are not using them for AMD GPUs, so they
			// will be zero.
			if gpu.NumSMs > 0 {
				ch <- prometheus.MustNewConstMetric(
					c.cgGPUNumSMs,
					prometheus.GaugeValue,
					float64(gpu.NumSMs),
					c.cgroupManager.name,
					c.hostname,
					unit.Hostname,
					unit.UUID,
					gpu.Index,
					fmt.Sprintf("%s/gpu-%s", c.hostname, gpu.Index),
					gpu.UUID,
					"",
				)
			}
		}

		// Update mappers for instance GPUs
		for _, inst := range gpu.Instances {
			for _, unit := range inst.ComputeUnits {
				// If sharing is available, estimate coefficient
				value := 1.0
				if inst.CurrentShares > 0 && unit.NumShares > 0 {
					value = float64(unit.NumShares) / float64(inst.CurrentShares)
				}

				ch <- prometheus.MustNewConstMetric(
					c.cgGPUFlag,
					prometheus.GaugeValue,
					value,
					c.cgroupManager.name,
					c.hostname,
					unit.Hostname,
					unit.UUID,
					inst.Index,
					fmt.Sprintf("%s/gpu-%s", c.hostname, inst.Index),
					gpu.UUID,
					strconv.FormatUint(inst.GPUInstID, 10),
				)

				// For GPU instances, export number of SMs/CUs as well
				if inst.NumSMs > 0 {
					ch <- prometheus.MustNewConstMetric(
						c.cgGPUNumSMs,
						prometheus.GaugeValue,
						float64(inst.NumSMs),
						c.cgroupManager.name,
						c.hostname,
						unit.Hostname,
						unit.UUID,
						inst.Index,
						fmt.Sprintf("%s/gpu-%s", c.hostname, inst.Index),
						gpu.UUID,
						strconv.FormatUint(inst.GPUInstID, 10),
					)
				}
			}
		}
	}
}

// update gets metrics of current active cgroups.
func (c *cgroupCollector) update(cgroups []cgroup) []cgMetric {
	// Start wait group for go routines
	wg := &sync.WaitGroup{}
	wg.Add(len(cgroups))

	// Initialise metrics
	metrics := make([]cgMetric, len(cgroups))

	// No need for any lock primitives here as we read/write
	// a different element of slice in each go routine
	for i, cgroup := range cgroups {
		go func(idx int) {
			defer wg.Done()

			metrics[idx] = c.stats(cgroup)
		}(i)
	}

	// Wait for all go routines
	wg.Wait()

	return metrics
}

// stats get metrics of a given cgroup path.
func (c *cgroupCollector) stats(cgrp cgroup) cgMetric {
	if c.cgroupManager.mode == cgroups.Unified {
		return c.statsV2(cgrp)
	} else {
		return c.statsV1(cgrp)
	}
}

// cpusFromCPUSet returns number of milli CPUs from cpuset cgroup.
func (c *cgroupCollector) cpusFromCPUSet(path string) (int, error) {
	var cpusPath string
	if c.cgroupManager.mode == cgroups.Unified {
		cpusPath = fmt.Sprintf("%s%s/cpuset.cpus.effective", *cgroupfsPath, path)
	} else {
		cpusPath = fmt.Sprintf("%s/cpuset%s/cpuset.cpus", *cgroupfsPath, path)
	}

	if !fileExists(cpusPath) {
		return -1, fmt.Errorf("cpuset file %s not found", cpusPath)
	}

	cpusData, err := os.ReadFile(cpusPath)
	if err != nil {
		c.logger.Error("Error reading cpuset", "cpuset", cpusPath, "err", err)

		return -1, err
	}

	// Parse cpuset range
	cpus, err := parseRange(strings.TrimSuffix(string(cpusData), "\n"))
	if err != nil {
		c.logger.Error("Error parsing cpuset", "cpuset", cpusPath, "err", err)

		return -1, err
	}

	return len(cpus) * milliCPUtoCPU, nil
}

// cpusFromCPUSetUsingDefault returns number of milli CPUs from a default value passed if valid or
// from cpuset cgroup.
func (c *cgroupCollector) cpusFromCPUSetUsingDefault(path string, ncpusDefault int) (int, error) {
	// In the case of LSF, while building cgroups we pass ncpus info fetched from
	// bjobs command. If non zero value found, that should be the correct value
	// and we use it directly. If not, we fallback to CPUSet cgroup
	if ncpusDefault > 0 {
		return ncpusDefault * milliCPUtoCPU, nil
	} else {
		return c.cpusFromCPUSet(path)
	}
}

// cpusFromChildren returns number of milli CPUs from child cgroups.
func (c *cgroupCollector) cpusFromChildren(path string) (int, error) {
	// Escape \x2d to get correct path
	path = strings.Trim(strconv.Quote(path), `"`)

	// For libvirt, there will be a vcpu* child cgroup for each
	// virtual CPU
	// In cgroup v1, they are flat whereas in cgroup v2 they are inside libvirt folder
	var vcpuPath string

	if c.cgroupManager.mode == cgroups.Unified && !c.cgroupManager.nonSystemdLayout {
		vcpuPath = fmt.Sprintf("%s%s/libvirt/vcpu*", c.cgroupManager.root, path)
	} else {
		vcpuPath = fmt.Sprintf("%s%s/vcpu*", c.cgroupManager.root, path)
	}

	matches, err := filepath.Glob(vcpuPath)
	if err != nil {
		c.logger.Error("Error finding vcpu* cgroups", "path", path, "err", err)

		return -1, err
	}

	return len(matches) * milliCPUtoCPU, nil
}

// cpusFromShares returns number of milli CPUs from cpu shares/weight from cgroup.
func (c *cgroupCollector) cpusFromShares(path string) (int, error) {
	// In cgroups v1, cpushares must be read whereas in cgroups v2
	// cpuweight must be read
	var filePath string

	switch c.cgroupManager.mode { //nolint: exhaustive
	case cgroups.Unified:
		filePath = fmt.Sprintf("%s%s/cpu.weight", c.cgroupManager.root, path)
	default:
		filePath = fmt.Sprintf("%s%s/cpu.shares", c.cgroupManager.root, path)
	}

	b, err := os.ReadFile(filePath)
	if err != nil {
		c.logger.Error("Error reading shares/weight file", "path", filePath, "err", err)

		return -1, err
	}

	// Convert to int
	val, err := strconv.ParseInt(strings.Trim(string(b), "\n"), 10, 64)
	if err != nil {
		c.logger.Error("Error parsing integer string", "path", filePath, "err", err)

		return -1, err
	}

	// If cgroups is v2, convert weight to shares
	// Ref: https://github.com/kubernetes/kubernetes/blob/f5da3b717fc2177b05b9cd23a0e2711d42f74cad/pkg/kubelet/cm/cgroup_manager_linux.go#L570-L574
	// Ref: https://victoriametrics.com/blog/kubernetes-cpu-go-gomaxprocs/
	if c.cgroupManager.mode == cgroups.Unified {
		val = (((val - 1) * 262142) / 9999) + 2
	}

	// Check bounds on shares
	if val < minShares {
		val = minShares
	}

	if val > maxShares {
		val = maxShares
	}

	// Convert to int
	var shares int
	if val > math.MaxInt {
		shares = math.MaxInt
	} else {
		shares = int(val)
	}

	// Convert shares to milli CPUs
	// Ref: https://github.com/kubernetes/kubernetes/blob/f5da3b717fc2177b05b9cd23a0e2711d42f74cad/pkg/kubelet/cm/helpers_linux.go#L85-L101
	milliCPUs := shares * milliCPUtoCPU / sharesPerCPU

	return milliCPUs, nil
}

// getCPUs returns number of milli CPUs in the cgroup.
func (c *cgroupCollector) getCPUs(path string, ncpusDefault int) (int, error) {
	switch c.cgroupManager.id {
	case slurm:
		return c.cpusFromCPUSet(path)
	case lsf:
		return c.cpusFromCPUSetUsingDefault(path, ncpusDefault)
	case libvirt:
		return c.cpusFromChildren(path)
	case k8s:
		return c.cpusFromShares(path)
	default:
		return -1, errUnknownManager
	}
}

// statsV1 fetches metrics from cgroups v1.
func (c *cgroupCollector) statsV1(cgrp cgroup) cgMetric {
	path := cgrp.path.rel
	metric := cgMetric{
		cgroup: cgrp,
	}

	c.logger.Debug("Loading cgroup v1", "path", path)

	ctrl, err := cgroup1.Load(cgroup1.StaticPath(path), cgroup1.WithHierarchy(subsystem))
	if err != nil {
		metric.err = true

		c.logger.Error("Failed to load cgroups", "path", path, "err", err)

		return metric
	}

	// Load cgroup stats
	stats, err := ctrl.Stat(cgroup1.IgnoreNotExist)
	if err != nil {
		metric.err = true

		c.logger.Error("Failed to stat cgroups", "path", path, "err", err)

		return metric
	}

	if stats == nil {
		metric.err = true

		c.logger.Error("Cgroup stats are nil", "path", path)

		return metric
	}

	// Get CPU stats
	if stats.GetCPU() != nil {
		if stats.GetCPU().GetUsage() != nil {
			metric.cpuMetrics = &cpuMetrics{
				cpuUser:   new(float64(stats.GetCPU().GetUsage().GetUser()) / 1000000000.0),
				cpuSystem: new(float64(stats.GetCPU().GetUsage().GetKernel()) / 1000000000.0),
				cpuTotal:  new(float64(stats.GetCPU().GetUsage().GetTotal()) / 1000000000.0),
			}
		}
	}

	ncpus, err := c.getCPUs(path, cgrp.ncpus)
	if err == nil {
		if metric.cpuMetrics != nil {
			metric.cpuMetrics.cpus = &ncpus
		} else {
			metric.cpuMetrics = &cpuMetrics{
				cpus: &ncpus,
			}
		}
	}

	// Get memory stats
	if stats.GetMemory() != nil {
		metric.memoryMetrics = &memoryMetrics{
			memoryRSS:   new(float64(stats.GetMemory().GetTotalRSS())),
			memoryCache: new(float64(stats.GetMemory().GetTotalCache())),
		}

		if stats.GetMemory().GetUsage() != nil {
			metric.memoryMetrics.memoryUsed = new(float64(stats.GetMemory().GetUsage().GetUsage()))
			// If memory usage limit is set as "max", cgroups lib will set it to
			// math.MaxUint64. Here we replace it with total system memory
			if stats.GetMemory().GetUsage().GetLimit() == math.MaxUint64 && c.hostMemInfo["MemTotal_bytes"] > 0 {
				metric.memoryMetrics.memoryTotal = new(c.hostMemInfo["MemTotal_bytes"])
			} else {
				metric.memoryMetrics.memoryTotal = new(float64(stats.GetMemory().GetUsage().GetLimit()))
			}
		}

		if stats.GetMemory().GetSwap() != nil {
			metric.extendedMemoryMetrics = &extendedMemoryMetrics{
				memswUsed:       new(float64(stats.GetMemory().GetSwap().GetUsage())),
				memoryFailCount: new(float64(stats.GetMemory().GetUsage().GetFailcnt())),
				memoryShMem:     new(float64(stats.GetMemory().GetShMem())),
				memPgMajFaults:  new(float64(stats.GetMemory().GetTotalPgMajFault())),
			}
			// If memory usage limit is set as "max", cgroups lib will set it to
			// math.MaxUint64. Here we replace it with total system memory
			if stats.GetMemory().GetSwap().GetLimit() == math.MaxUint64 {
				switch {
				case c.hostMemInfo["SwapTotal_bytes"] > 0:
					metric.extendedMemoryMetrics.memswTotal = new(c.hostMemInfo["SwapTotal_bytes"])
				case c.hostMemInfo["MemTotal_bytes"] > 0:
					metric.extendedMemoryMetrics.memswTotal = new(c.hostMemInfo["MemTotal_bytes"])
				default:
					metric.extendedMemoryMetrics.memswTotal = new(float64(stats.GetMemory().GetSwap().GetLimit()))
				}
			} else {
				metric.extendedMemoryMetrics.memswTotal = new(float64(stats.GetMemory().GetSwap().GetLimit()))
			}

			metric.extendedMemoryMetrics.memswFailCount = new(float64(stats.GetMemory().GetSwap().GetFailcnt()))
		}
	}

	if stats.GetMemoryOomControl() != nil {
		oomKills := float64(stats.GetMemoryOomControl().GetOomKill())
		if metric.extendedMemoryMetrics != nil {
			metric.extendedMemoryMetrics.memOOMKillsTotal = &oomKills
		} else {
			metric.extendedMemoryMetrics = &extendedMemoryMetrics{
				memOOMKillsTotal: &oomKills,
			}
		}
	}

	// Get block IO stats
	if stats.GetBlkio() != nil && (len(stats.GetBlkio().GetIoServiceBytesRecursive()) > 0 || len(stats.GetBlkio().GetIoServicedRecursive()) > 0) {
		metric.blkioMetrics = &blkioMetrics{
			blkioReadBytes:  make(map[string]*float64),
			blkioReadReqs:   make(map[string]*float64),
			blkioWriteBytes: make(map[string]*float64),
			blkioWriteReqs:  make(map[string]*float64),
		}

		for _, stat := range stats.GetBlkio().GetIoServiceBytesRecursive() {
			devName := c.blockDevices[fmt.Sprintf("%d:%d", stat.GetMajor(), stat.GetMinor())]

			if stat.GetOp() == readOp {
				metric.blkioMetrics.blkioReadBytes[devName] = new(float64(stat.GetValue()))
			} else if stat.GetOp() == writeOp {
				metric.blkioMetrics.blkioWriteBytes[devName] = new(float64(stat.GetValue()))
			}
		}

		for _, stat := range stats.GetBlkio().GetIoServicedRecursive() {
			devName := c.blockDevices[fmt.Sprintf("%d:%d", stat.GetMajor(), stat.GetMinor())]

			if stat.GetOp() == readOp {
				metric.blkioMetrics.blkioReadReqs[devName] = new(float64(stat.GetValue()))
			} else if stat.GetOp() == writeOp {
				metric.blkioMetrics.blkioWriteReqs[devName] = new(float64(stat.GetValue()))
			}
		}
	}

	// Get RDMA metrics if available
	if stats.GetRdma() != nil && len(stats.GetRdma().GetCurrent()) > 0 {
		metric.rdmaMetrics = &rdmaMetrics{
			rdmaHCAHandles: make(map[string]*float64),
			rdmaHCAObjects: make(map[string]*float64),
		}

		for _, device := range stats.GetRdma().GetCurrent() {
			metric.rdmaMetrics.rdmaHCAHandles[device.GetDevice()] = new(float64(device.GetHcaHandles()))
			metric.rdmaMetrics.rdmaHCAObjects[device.GetDevice()] = new(float64(device.GetHcaObjects()))
		}
	}

	return metric
}

// statsV2 fetches metrics from cgroups v2.
func (c *cgroupCollector) statsV2(cgrp cgroup) cgMetric {
	path := cgrp.path.rel
	metric := cgMetric{
		cgroup: cgrp,
	}

	c.logger.Debug("Loading cgroup v2", "path", path)

	// Load cgroups
	ctrl, err := cgroup2.Load(path, cgroup2.WithMountpoint(*cgroupfsPath))
	if err != nil {
		metric.err = true

		c.logger.Error("Failed to load cgroups", "path", path, "err", err)

		return metric
	}

	// Get stats from cgroup
	stats, err := ctrl.Stat()
	if err != nil {
		metric.err = true

		c.logger.Error("Failed to stat cgroups", "path", path, "err", err)

		return metric
	}

	if stats == nil {
		metric.err = true

		c.logger.Error("Cgroup stats are nil", "path", path)

		return metric
	}

	// Get CPU stats
	if stats.GetCPU() != nil {
		metric.cpuMetrics = &cpuMetrics{
			cpuUser:   new(float64(stats.GetCPU().GetUserUsec()) / 1000000.0),
			cpuSystem: new(float64(stats.GetCPU().GetSystemUsec()) / 1000000.0),
			cpuTotal:  new(float64(stats.GetCPU().GetUsageUsec()) / 1000000.0),
		}

		if stats.GetCPU().GetPSI() != nil {
			metric.psiMetrics = &psiMetrics{
				cpuPressure: new(float64(stats.GetCPU().GetPSI().GetFull().GetTotal()) / 1000000.0),
			}
		}
	}

	ncpus, err := c.getCPUs(path, cgrp.ncpus)
	if err == nil {
		if metric.cpuMetrics != nil {
			metric.cpuMetrics.cpus = &ncpus
		} else {
			metric.cpuMetrics = &cpuMetrics{
				cpus: &ncpus,
			}
		}
	}

	// Get memory stats
	// cgroups2 does not expose swap memory events. So we dont set memswFailCount
	if stats.GetMemory() != nil {
		metric.memoryMetrics = &memoryMetrics{
			memoryUsed: new(float64(stats.GetMemory().GetUsage())),
		}
		// If memory usage limit is set as "max", cgroups lib will set it to
		// math.MaxUint64. Here we replace it with total system memory
		if stats.GetMemory().GetUsageLimit() == math.MaxUint64 && c.hostMemInfo["MemTotal_bytes"] > 0 {
			metric.memoryMetrics.memoryTotal = new(c.hostMemInfo["MemTotal_bytes"])
		} else {
			metric.memoryMetrics.memoryTotal = new(float64(stats.GetMemory().GetUsageLimit()))
		}

		metric.memoryMetrics.memoryCache = new(float64(stats.GetMemory().GetFile())) // This is page cache
		metric.memoryMetrics.memoryRSS = new(float64(stats.GetMemory().GetAnon()))

		// Extended memory metrics
		metric.extendedMemoryMetrics = &extendedMemoryMetrics{
			memswUsed:             new(float64(stats.GetMemory().GetSwapUsage())),
			memoryShMem:           new(float64(stats.GetMemory().GetShmem())),
			memPgMajFaults:        new(float64(stats.GetMemory().GetPgmajfault())),
			memWorksetRefaultFile: new(float64(stats.GetMemory().GetWorkingsetActivateFile())),
			memWorksetRefaultAnon: new(float64(stats.GetMemory().GetWorkingsetActivateAnon())),
		}
		// If memory usage limit is set as "max", cgroups lib will set it to
		// math.MaxUint64. Here we replace it with either total swap/system memory
		if stats.GetMemory().GetSwapLimit() == math.MaxUint64 {
			switch {
			case c.hostMemInfo["SwapTotal_bytes"] > 0:
				metric.extendedMemoryMetrics.memswTotal = new(c.hostMemInfo["SwapTotal_bytes"])
			case c.hostMemInfo["MemTotal_bytes"] > 0:
				metric.extendedMemoryMetrics.memswTotal = new(c.hostMemInfo["MemTotal_bytes"])
			default:
				metric.extendedMemoryMetrics.memswTotal = new(float64(stats.GetMemory().GetSwapLimit()))
			}
		} else {
			metric.extendedMemoryMetrics.memswTotal = new(float64(stats.GetMemory().GetSwapLimit()))
		}

		if stats.GetMemory().GetPSI() != nil {
			memPressure := float64(stats.GetMemory().GetPSI().GetFull().GetTotal()) / 1000000.0
			if metric.psiMetrics != nil {
				metric.psiMetrics.memoryPressure = &memPressure
			} else {
				metric.psiMetrics = &psiMetrics{
					memoryPressure: &memPressure,
				}
			}
		}
	}
	// Get memory events
	if stats.GetMemoryEvents() != nil {
		metric.extendedMemoryMetrics.memoryFailCount = new(float64(stats.GetMemoryEvents().GetMax()))
		metric.extendedMemoryMetrics.memOOMKillsTotal = new(float64(stats.GetMemoryEvents().GetOomKill()))
	}

	// Get block IO stats
	if stats.GetIo() != nil && len(stats.GetIo().GetUsage()) > 0 {
		metric.blkioMetrics = &blkioMetrics{
			blkioReadBytes:  make(map[string]*float64),
			blkioReadReqs:   make(map[string]*float64),
			blkioWriteBytes: make(map[string]*float64),
			blkioWriteReqs:  make(map[string]*float64),
		}

		for _, stat := range stats.GetIo().GetUsage() {
			devName := c.blockDevices[fmt.Sprintf("%d:%d", stat.GetMajor(), stat.GetMinor())]
			metric.blkioMetrics.blkioReadBytes[devName] = new(float64(stat.GetRbytes()))
			metric.blkioMetrics.blkioReadReqs[devName] = new(float64(stat.GetRios()))
			metric.blkioMetrics.blkioWriteBytes[devName] = new(float64(stat.GetWbytes()))
			metric.blkioMetrics.blkioWriteReqs[devName] = new(float64(stat.GetWios()))
		}

		if stats.GetIo().GetPSI() != nil {
			blkPressure := float64(stats.GetIo().GetPSI().GetFull().GetTotal()) / 1000000.0
			if metric.psiMetrics != nil {
				metric.psiMetrics.blkioPressure = &blkPressure
			} else {
				metric.psiMetrics = &psiMetrics{
					blkioPressure: &blkPressure,
				}
			}
		}
	}

	// Get RDMA stats
	if stats.GetRdma() != nil && len(stats.GetRdma().GetCurrent()) > 0 {
		metric.rdmaMetrics = &rdmaMetrics{
			rdmaHCAHandles: make(map[string]*float64),
			rdmaHCAObjects: make(map[string]*float64),
		}

		for _, device := range stats.GetRdma().GetCurrent() {
			metric.rdmaMetrics.rdmaHCAHandles[device.GetDevice()] = new(float64(device.GetHcaHandles()))
			metric.rdmaMetrics.rdmaHCAObjects[device.GetDevice()] = new(float64(device.GetHcaObjects()))
		}
	}

	return metric
}

// subsystem returns cgroups v1 subsystems.
func subsystem() ([]cgroup1.Subsystem, error) {
	s := []cgroup1.Subsystem{
		cgroup1.NewCpuacct(*cgroupfsPath),
		cgroup1.NewMemory(*cgroupfsPath),
		cgroup1.NewRdma(*cgroupfsPath),
		cgroup1.NewPids(*cgroupfsPath),
		cgroup1.NewBlkio(*cgroupfsPath),
		cgroup1.NewCpuset(*cgroupfsPath),
	}

	return s, nil
}

// cgroupController is a container for cgroup controllers in v1.
type cgroupController struct {
	id     uint64 // Hierarchy unique ID
	idx    uint64 // Cgroup SubSys index
	name   string // Controller name
	active bool   // Will be set to true if controller is set and active
}

// parseCgroupSubSysIds returns cgroup controllers for cgroups v1.
func parseCgroupSubSysIds() ([]cgroupController, error) {
	var cgroupControllers []cgroupController

	// Read /proc/cgroups file
	file, err := os.Open(procFilePath("cgroups"))
	if err != nil {
		return nil, err
	}

	defer file.Close()

	fscanner := bufio.NewScanner(file)

	var idx uint64 = 0

	fscanner.Scan() // ignore first entry

	for fscanner.Scan() {
		line := fscanner.Text()
		fields := strings.Fields(line)

		/* We care only for the controllers that we want */
		if idx >= cgroupSubSysCount {
			/* Maybe some cgroups are not upstream? */
			return cgroupControllers, fmt.Errorf(
				"cgroup default subsystem '%s' is indexed at idx=%d higher than CGROUP_SUBSYS_COUNT=%d",
				fields[0],
				idx,
				cgroupSubSysCount,
			)
		}

		id, err := strconv.ParseUint(fields[1], 10, 32)
		if err == nil {
			cgroupControllers = append(cgroupControllers, cgroupController{
				id:     id,
				idx:    idx,
				name:   fields[0],
				active: true,
			})
		}

		idx++
	}

	return cgroupControllers, nil
}
