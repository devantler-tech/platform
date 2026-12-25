// Package tetragonexportfilters checks which process events production's Tetragon
// agent leaves out of its export file.
package tetragonexportfilters

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"sigs.k8s.io/yaml"
)

const (
	pod      = "instance-manager-0123456789abcdef0123456789abcdef"
	longhorn = "longhorn-system"
	nvme     = "/usr/local/sbin/nvme"
	lsblk    = "/usr/bin/lsblk"
	nsenter  = "/usr/bin/nsenter"
	manager  = "/usr/local/bin/longhorn-instance-manager"
	enter    = "--mount=/proc/1/ns/mnt --ipc=/proc/1/ns/ipc --net=/proc/1/ns/net "
	dmsetup  = "/usr/sbin/dmsetup"
	nc       = "/usr/bin/nc"
	probe    = "/usr/local/bin/instance-manager-liveness-probe"
	deps     = "deps pvc-01234567-89ab-cdef-0123-456789abcdef -o devname"
	portOpen = "-zv -w 11 localhost 8500"
	probeV1  = probe + " --timeout 11"
	probeV2  = probeV1 + " --data-engine v2"
	probeSh  = "-c \"" + probeV2 + "\""
	// The manager pods are separate from the instance managers.
	managerPod = "longhorn-manager-abcde"
	managerBin = "/usr/local/sbin/longhorn-manager"
)

// filter holds the Tetragon filter fields this list uses. Unknown fields fail the
// decode, so a condition this test does not evaluate cannot slip in.
type filter struct {
	HealthCheck     bool     `json:"health_check"`
	EventSet        []string `json:"event_set"`
	Namespace       []string `json:"namespace"`
	PodRegex        []string `json:"pod_regex"`
	BinaryRegex     []string `json:"binary_regex"`
	ParentRegex     []string `json:"parent_binary_regex"`
	ParentArgsRegex []string `json:"parent_arguments_regex"`
	ArgumentsRegex  []string `json:"arguments_regex"`
}

type event struct {
	kind, namespace, pod, parent, binary, arguments, parentArguments string
}

func matchesAny(t *testing.T, patterns []string, value string) bool {
	t.Helper()
	for _, pattern := range patterns {
		// Tetragon compiles these with the same package.
		if regexp.MustCompile(pattern).MatchString(value) {
			return true
		}
	}
	return len(patterns) == 0
}

// dropped mirrors Tetragon: one matching line drops the event, and a line matches
// only when every field it sets matches.
func dropped(t *testing.T, filters []filter, ev event) bool {
	t.Helper()
	for _, f := range filters {
		if f.HealthCheck {
			continue
		}
		if (len(f.EventSet) == 0 || slices.Contains(f.EventSet, ev.kind)) &&
			(len(f.Namespace) == 0 || slices.Contains(f.Namespace, ev.namespace)) &&
			matchesAny(t, f.PodRegex, ev.pod) &&
			matchesAny(t, f.BinaryRegex, ev.binary) &&
			matchesAny(t, f.ParentRegex, ev.parent) &&
			matchesAny(t, f.ParentArgsRegex, ev.parentArguments) &&
			matchesAny(t, f.ArgumentsRegex, ev.arguments) {
			return true
		}
	}
	return false
}

func loadDenyList(t *testing.T) []filter {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..",
		"k8s", "bases", "infrastructure", "controllers", "tetragon", "helm-release.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var found []filter
	for _, document := range bytes.Split(raw, []byte("\n---\n")) {
		var release map[string]any
		if err := yaml.Unmarshal(document, &release); err != nil {
			t.Fatal(err)
		}
		if release["kind"] != "HelmRelease" {
			continue
		}
		// Helm matches keys by exact case, so read them the same way: decoding
		// into a struct would also accept a misspelled key that Helm ignores.
		value := any(release)
		for _, key := range []string{"spec", "values", "tetragon", "exportDenyList"} {
			fields, ok := value.(map[string]any)
			if !ok {
				t.Fatalf("no mapping holds %q", key)
			}
			value = fields[key]
		}
		list, _ := value.(string)
		decoder := json.NewDecoder(bytes.NewBufferString(list))
		decoder.DisallowUnknownFields()
		for {
			var f filter
			if err := decoder.Decode(&f); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("deny list is not valid filter JSON: %v", err)
			}
			found = append(found, f)
		}
	}
	if len(found) == 0 {
		t.Fatal("no export deny list found; the chart's defaults would apply")
	}
	return found
}

func TestChartDefaultsAreKept(t *testing.T) {
	filters := loadDenyList(t)
	if !slices.ContainsFunc(filters, func(f filter) bool { return f.HealthCheck }) {
		t.Error("the health check line is missing")
	}
	for _, namespace := range []string{"", "cilium", "kube-system"} {
		if !dropped(t, filters, event{"PROCESS_EXEC", namespace, "any", "/bin/bash", "/bin/sh", "-c id", ""}) {
			t.Errorf("events from namespace %q are no longer left out", namespace)
		}
	}
}

func TestLonghornPollingIsDropped(t *testing.T) {
	filters := loadDenyList(t)
	// The argument lists of longhorn-instance-manager v1.13.0 (go-spdk-helper
	// nvmecli.go and device.go, longhorn-spdk-engine block.go).
	commands := map[string][]string{
		nvme: {
			"--version", "--show-hostnqn", "list -o json",
			"list-subsys -o json", "list-subsys -o json /dev/nvme1n1",
		},
		lsblk: {
			"-l -n -o NAME,MAJ:MIN", "/dev/nvme1n1 -n -o NAME,MAJ:MIN --nodeps",
			"--nodeps -l -J -n -o MAJ:MIN /dev/nvme1n1", "-O -J /dev/disk/by-id/nvme-a_b.1-part1",
		},
	}
	names := map[string]string{nvme: "nvme ", lsblk: "lsblk "}
	for _, kind := range []string{"PROCESS_EXEC", "PROCESS_EXIT"} {
		if !dropped(t, filters, event{kind, longhorn, pod, manager, nsenter, "-V", ""}) {
			t.Errorf("%s nsenter -V is still exported", kind)
		}
		for binary, list := range commands {
			for _, arguments := range list {
				if !dropped(t, filters, event{kind, longhorn, pod, nsenter, binary, arguments, enter + names[binary] + arguments}) {
					t.Errorf("%s %s %s is still exported", kind, binary, arguments)
				}
				if !dropped(t, filters, event{kind, longhorn, pod, manager, nsenter, enter + names[binary] + arguments, ""}) {
					t.Errorf("%s nsenter %s%s is still exported", kind, names[binary], arguments)
				}
			}
		}
	}
}

// The argument lists of Longhorn v1.13.0: go-spdk-helper dmsetup.go, go-common-libs
// ns/executor.go, and the instance manager's package/instance-manager-liveness-probe.
func TestLonghornChecksAreDropped(t *testing.T) {
	filters := loadDenyList(t)
	const exec, exit = "PROCESS_EXEC", "PROCESS_EXIT"
	var checks []event
	for _, kind := range []string{exec, exit} {
		checks = append(checks,
			event{kind, longhorn, pod, manager, nsenter, enter + "dmsetup " + deps, ""},
			event{kind, longhorn, pod, nsenter, dmsetup, deps, enter + "dmsetup " + deps},
			event{kind, longhorn, managerPod, managerBin, nsenter, "-V", ""},
			event{kind, longhorn, pod, "/bin/sh", probe, probeV2, probeSh},
			event{kind, longhorn, pod, "/bin/sh", probe, probeV1, "-c \"" + probeV1 + "\""},
		)
		for _, port := range []string{"8500", "8501", "8502", "8503", "8504"} {
			checks = append(checks,
				event{kind, longhorn, pod, probe, nc, "-zv -w 11 localhost " + port, probeV2},
				event{kind, longhorn, pod, probe, nc, "-zv -w 11 localhost " + port, probeV1},
			)
		}
	}
	checks = append(checks, event{exit, longhorn, pod, probe, probe, probeV2, probeV2})
	for _, ev := range checks {
		if !dropped(t, filters, ev) {
			t.Errorf("still exported: %+v", ev)
		}
	}
}

func TestEverythingElseIsExported(t *testing.T) {
	filters := loadDenyList(t)
	const exec = "PROCESS_EXEC"
	for name, ev := range map[string]event{
		"nvme connect":                   {exec, longhorn, pod, nsenter, nvme, "connect -t tcp --nqn nqn.example -a 192.0.2.1 -s 1 -o json", enter + "nvme list -o json"},
		"nvme disconnect":                {exec, longhorn, pod, nsenter, nvme, "disconnect --nqn nqn.example", enter + "nvme list -o json"},
		"nvme discover":                  {exec, longhorn, pod, nsenter, nvme, "discover -t tcp -a 192.0.2.1 -s 1 -o json", enter + "nvme list -o json"},
		"nvme format":                    {exec, longhorn, pod, nsenter, nvme, "format /dev/nvme1n1", enter + "nvme list -o json"},
		"nvme from a shell":              {exec, longhorn, pod, "/bin/bash", nvme, "list -o json", ""},
		"lsblk from a shell":             {exec, longhorn, pod, "/bin/bash", lsblk, "-l -n -o NAME,MAJ:MIN", ""},
		"nsenter from a shell":           {exec, longhorn, pod, "/bin/bash", nsenter, enter + "nvme list -o json", ""},
		"nvme on the host":               {exec, longhorn, pod, nsenter, nvme, "list -o json", "--mount=/host/proc/1/ns/mnt nvme list -o json"},
		"lsblk, other namespace":         {exec, longhorn, pod, nsenter, lsblk, "-l -n -o NAME,MAJ:MIN", "--mount=/proc/42/ns/mnt --ipc=/proc/42/ns/ipc --net=/proc/42/ns/net lsblk -l -n -o NAME,MAJ:MIN"},
		"nvme, mount overridden":         {exec, longhorn, pod, nsenter, nvme, "list -o json", enter + "--mount=/host/proc/1/ns/mnt nvme list -o json"},
		"lsblk, mount overridden":        {exec, longhorn, pod, nsenter, lsblk, "-l -n -o NAME,MAJ:MIN", enter + "--mount=/host/proc/1/ns/mnt lsblk -l -n -o NAME,MAJ:MIN"},
		"nsenter, mount overridden":      {exec, longhorn, pod, manager, nsenter, enter + "--mount=/host/proc/1/ns/mnt nvme list -o json", ""},
		"nvme by full path":              {exec, longhorn, pod, nsenter, nvme, "list -o json", enter + nvme + " list -o json"},
		"nvme, parent arguments unknown": {exec, longhorn, pod, nsenter, nvme, "list -o json", ""},
		"nvme, parent unknown":           {exec, longhorn, pod, "", nvme, "list -o json", ""},
		"nvme without arguments":         {exec, longhorn, pod, nsenter, nvme, "", enter + "nvme list -o json"},
		"nvme list with more":            {exec, longhorn, pod, nsenter, nvme, "list -o json --verbose", enter + "nvme list -o json"},
		"nvme list, second line":         {exec, longhorn, pod, nsenter, nvme, "list -o json\nformat /dev/nvme1n1", enter + "nvme list -o json"},
		"nvme elsewhere on disk":         {exec, longhorn, pod, nsenter, "/tmp/nvme", "list -o json", enter + "nvme list -o json"},
		"lsblk of another path":          {exec, longhorn, pod, nsenter, lsblk, "/etc/shadow -n -o NAME,MAJ:MIN --nodeps", enter + "lsblk /etc/shadow -n -o NAME,MAJ:MIN --nodeps"},
		"lsblk without arguments":        {exec, longhorn, pod, nsenter, lsblk, "", enter + "lsblk -l -n -o NAME,MAJ:MIN"},
		"nsenter shell":                  {exec, longhorn, pod, manager, nsenter, enter + "sh", ""},
		"nsenter shell with nvme":        {exec, longhorn, pod, manager, nsenter, enter + `sh -c "nvme list -o json"`, ""},
		"nsenter nvme connect":           {exec, longhorn, pod, manager, nsenter, enter + "nvme connect -t tcp", ""},
		"nsenter host namespaces":        {exec, longhorn, pod, manager, nsenter, "--mount=/host/proc/1/ns/mnt --ipc=/host/proc/1/ns/ipc --net=/host/proc/1/ns/net nvme list -o json", ""},
		"nsenter other process":          {exec, longhorn, pod, manager, nsenter, "--mount=/proc/42/ns/mnt --ipc=/proc/42/ns/ipc --net=/proc/42/ns/net nvme list -o json", ""},
		"nsenter target":                 {exec, longhorn, pod, manager, nsenter, "-t 1 -m nvme list -o json", ""},
		"another program":                {exec, longhorn, pod, nsenter, "/bin/sh", "list -o json", enter + "nvme list -o json"},
		"another Longhorn pod":           {exec, longhorn, "longhorn-manager-abcde", nsenter, nvme, "list -o json", enter + "nvme list -o json"},
		"pod with a similar name":        {exec, longhorn, pod + "-x", nsenter, nvme, "list -o json", enter + "nvme list -o json"},
		"another namespace":              {exec, "default", pod, nsenter, nvme, "list -o json", enter + "nvme list -o json"},
		"dmsetup suspend":                {exec, longhorn, pod, nsenter, dmsetup, "suspend pvc-01234567-89ab-cdef-0123-456789abcdef", enter + "dmsetup " + deps},
		"dmsetup remove":                 {exec, longhorn, pod, nsenter, dmsetup, "remove pvc-01234567-89ab-cdef-0123-456789abcdef", enter + "dmsetup " + deps},
		"dmsetup deps, every device":     {exec, longhorn, pod, nsenter, dmsetup, "deps -o devname", enter + "dmsetup " + deps},
		"dmsetup from a shell":           {exec, longhorn, pod, "/bin/bash", dmsetup, deps, ""},
		"dmsetup, mount overridden":      {exec, longhorn, pod, nsenter, dmsetup, deps, enter + "--mount=/host/proc/1/ns/mnt dmsetup " + deps},
		"nsenter dmsetup remove":         {exec, longhorn, pod, manager, nsenter, enter + "dmsetup remove pvc-01234567-89ab-cdef-0123-456789abcdef", ""},
		"nsenter dmsetup on the host":    {exec, longhorn, pod, manager, nsenter, "--mount=/host/proc/1/ns/mnt dmsetup " + deps, ""},
		"manager pod, host shell":        {exec, longhorn, managerPod, managerBin, nsenter, "--mount=/host/proc/1/ns/mnt sh", ""},
		"manager pod, host unmount":      {exec, longhorn, managerPod, managerBin, nsenter, "--mount=/host/proc/1/ns/mnt --ipc=/host/proc/1/ns/ipc umount -l /data", ""},
		"manager pod, nsenter by hand":   {exec, longhorn, managerPod, "/bin/bash", nsenter, "-V", ""},
		"manager pod, -V and a target":   {exec, longhorn, managerPod, managerBin, nsenter, "-V -t 1 -m sh", ""},
		"nc to another host":             {exec, longhorn, pod, probe, nc, "-zv -w 11 192.0.2.1 8500", probeV2},
		"nc to another port":             {exec, longhorn, pod, probe, nc, "-zv -w 11 localhost 22", probeV2},
		"nc that starts a shell":         {exec, longhorn, pod, probe, nc, "-e /bin/sh 192.0.2.1 8500", probeV2},
		"nc from a shell":                {exec, longhorn, pod, "/bin/bash", nc, portOpen, ""},
		"the probe by hand":              {exec, longhorn, pod, "/bin/bash", probe, probeV2, ""},
		"the probe after another step":   {exec, longhorn, pod, "/bin/sh", probe, probeV2, "-c \"id; " + probeV2 + "\""},
		"a program started by the probe": {exec, longhorn, pod, probe, "/bin/sh", "-c id", probeV2},
		"the probe starting itself":      {exec, longhorn, pod, probe, probe, probeV2, probeV2},
		"a traced kernel function":       {"PROCESS_KPROBE", longhorn, pod, nsenter, nvme, "list -o json", enter + "nvme list -o json"},
		"a traced file access hook":      {"PROCESS_LSM", longhorn, pod, manager, nsenter, "-V", ""},
	} {
		t.Run(name, func(t *testing.T) {
			if dropped(t, filters, ev) {
				t.Errorf("this event would be left out: %+v", ev)
			}
		})
	}
}

// Each program has its own line, so each condition is checked on every line.
func TestEveryConditionIsNeededOnEveryLine(t *testing.T) {
	filters := loadDenyList(t)
	polling := map[string]event{
		"nvme":            {"PROCESS_EXEC", longhorn, pod, nsenter, nvme, "list -o json", enter + "nvme list -o json"},
		"lsblk":           {"PROCESS_EXEC", longhorn, pod, nsenter, lsblk, "-l -n -o NAME,MAJ:MIN", enter + "lsblk -l -n -o NAME,MAJ:MIN"},
		"nsenter nvme":    {"PROCESS_EXEC", longhorn, pod, manager, nsenter, enter + "nvme list -o json", ""},
		"nsenter lsblk":   {"PROCESS_EXEC", longhorn, pod, manager, nsenter, enter + "lsblk -l -n -o NAME,MAJ:MIN", ""},
		"nsenter -V":      {"PROCESS_EXEC", longhorn, pod, manager, nsenter, "-V", ""},
		"nsenter dmsetup": {"PROCESS_EXEC", longhorn, pod, manager, nsenter, enter + "dmsetup " + deps, ""},
		"dmsetup":         {"PROCESS_EXEC", longhorn, pod, nsenter, dmsetup, deps, enter + "dmsetup " + deps},
		"manager pod":     {"PROCESS_EXEC", longhorn, managerPod, managerBin, nsenter, "-V", ""},
		"nc":              {"PROCESS_EXEC", longhorn, pod, probe, nc, portOpen, probeV2},
		"probe":           {"PROCESS_EXEC", longhorn, pod, "/bin/sh", probe, probeV2, probeSh},
		"probe subshell":  {"PROCESS_EXIT", longhorn, pod, probe, probe, probeV2, probeV2},
	}
	changes := map[string]func(*event){
		"kernel function":        func(ev *event) { ev.kind = "PROCESS_KPROBE" },
		"file access hook":       func(ev *event) { ev.kind = "PROCESS_LSM" },
		"another namespace":      func(ev *event) { ev.namespace = "default" },
		"another pod":            func(ev *event) { ev.pod = "longhorn-csi-plugin-abcde" },
		"longer pod name":        func(ev *event) { ev.pod += "-x" },
		"another directory":      func(ev *event) { ev.binary = "/tmp" + ev.binary },
		"longer program name":    func(ev *event) { ev.binary += ".old" },
		"another parent":         func(ev *event) { ev.parent = "/bin/bash" },
		"parent directory":       func(ev *event) { ev.parent = "/tmp" + ev.parent },
		"longer parent name":     func(ev *event) { ev.parent += ".old" },
		"one more argument":      func(ev *event) { ev.arguments += " --verbose" },
		"an argument in front":   func(ev *event) { ev.arguments = "--verbose " + ev.arguments },
		"no arguments":           func(ev *event) { ev.arguments = "" },
		"longer parent command":  func(ev *event) { ev.parentArguments += " --verbose" },
		"parent command unknown": func(ev *event) { ev.parentArguments = "" },
	}
	for line, base := range polling {
		if !dropped(t, filters, base) {
			t.Fatalf("%s: the unchanged event is exported, so its changes prove nothing", line)
		}
		for name, change := range changes {
			ev := base
			change(&ev)
			// The nsenter lines do not look at the parent's arguments.
			if ev == base || (base.binary == nsenter && ev.parentArguments != base.parentArguments) {
				continue
			}
			if dropped(t, filters, ev) {
				t.Errorf("%s, %s: this event would be left out: %+v", line, name, ev)
			}
		}
	}
}

// Only the chart's own namespaces are left out as a whole.
func TestNoOtherNamespaceIsLeftOut(t *testing.T) {
	for _, f := range loadDenyList(t) {
		if f.HealthCheck || len(f.BinaryRegex) > 0 {
			continue
		}
		if !slices.Equal(f.Namespace, []string{"", "cilium", "kube-system"}) {
			t.Errorf("a line without a program leaves out namespaces %q", f.Namespace)
		}
	}
}
