// Main-only, bounded observation of the existing Email serving container.
// Raw Kubernetes/probe data and native errors never become public output.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const approvedImage = "ghcr.io/devantler-tech/platform-private-mail-bootstrap@sha256:05ce801246615043ecd613c082f7b79216131f49831462a83e5c2afff237d9c1"
const approvedRoutedImage = "ghcr.io/devantler-tech/platform-private-mail-bootstrap@sha256:c00cd848d47cab10f60301facba02387cf34832f7d560cfaf206a008ed9e0ff9"
const approvedStorageSelectorSHA = "d11ea321157b321f3e5a6c6b96dc7ab4eccb116157edada63cade186df1ffb9e"
const approvedV2StorageSelectorSHA = "1daa574207dd56b87e6df55ecf41115dc97a34bcff373938d53319a537512898"
const originalStoreRoot = "/var/lib/stalwart"
const v2StoreRoot = "/var/lib/stalwart-v2"
const v2Volume = "v2-data"
const v2Claim = "email-data-encrypted-v2"
const approvedProxyMap = "email-client-proxy-kkm788c4m9"
const approvedProxyConfigSHA = "400a77329e2fcda3fea17c821593ef18f7ad2ca8f1fa32acfbf3b5f36aa6fb4c"
const maxOutput = 16384
const maxAPIOutput = 1048576
const publicConfig = `{"@type":"RocksDb","path":"/var/lib/stalwart/data","bufferSize":33554432,"cacheSize":33554432}`

//go:embed probe.sh
var podProbe string

type measurement struct {
	PID1Stalwart        bool     `json:"pid1_stalwart"`
	UID2000             bool     `json:"uid2000"`
	ConfigSHA256        string   `json:"config_sha256"`
	CertificateReadable bool     `json:"certificate_readable"`
	KeyReadable         bool     `json:"key_readable"`
	DataReadable        bool     `json:"data_readable"`
	DataWritable        bool     `json:"data_writable"`
	TemporaryWritable   bool     `json:"temporary_writable"`
	LockDevice          uint64   `json:"lock_device"`
	LockInode           uint64   `json:"lock_inode"`
	WriteLocks          []string `json:"write_locks"`
	ManagementListeners int      `json:"management_listeners"`
	RecoveryListeners   int      `json:"recovery_listeners"`
	RecoveryMode        bool     `json:"recovery_mode"`
	LocalHealth         int      `json:"local_health"`
}
type metadata struct{ Name, Namespace, UID, ResourceVersion string }
type container struct {
	Name, Image   string
	Command, Args []string
	Env, EnvFrom  []json.RawMessage
	VolumeMounts  []struct {
		Name, MountPath, SubPath, SubPathExpr string
		ReadOnly                              bool
	}
}
type pod struct {
	Metadata metadata
	Spec     struct {
		NodeName              string
		ShareProcessNamespace bool
		Containers            []container
		InitContainers        []container
		Volumes               []struct {
			Name      string
			ConfigMap *struct {
				Name     string
				Items    []json.RawMessage
				Optional bool
			}
			EmptyDir              *struct{ Medium, SizeLimit string }
			PersistentVolumeClaim *struct {
				ClaimName string
				ReadOnly  bool
			}
		}
	}
	Status struct {
		ContainerStatuses     []containerStatus
		InitContainerStatuses []containerStatus
	}
}
type containerStatus struct {
	Name, ContainerID, ImageID string
	RestartCount               int
	Ready                      bool
	State                      struct {
		Running    *struct{ StartedAt string }
		Terminated *struct{ ExitCode *int }
	}
}
type binding struct {
	UID, Node, ContainerID, ImageID, StartedAt                  string
	Restarts                                                    int
	ProxyConfig, ProxyContainerID, ProxyImageID, ProxyStartedAt string
	ProxyRestarts                                               int
	StorageSelectorID                                           string
	StorageMountBound, V2Store                                  bool
}
type storageSelection struct {
	containerID string
	v2          bool
}
type configMap struct {
	Metadata metadata
	Data     map[string]string
}
type executor func(context.Context, ...string) ([]byte, error)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var lockPattern = regexp.MustCompile(`^[0-9a-f]+:[0-9a-f]+:[0-9]+$`)

// hashBytes identifies only the already validated public startup configuration.
func hashBytes(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

// linuxDevice decodes Linux/glibc dev_t, independently of the observer host OS.
func linuxDevice(d uint64) string {
	major := ((d >> 8) & 0xfff) | ((d >> 32) & 0xfffff000)
	minor := (d & 0xff) | ((d >> 12) & 0xffffff00)
	return fmt.Sprintf("%02x:%02x", major, minor)
}

// classify returns one canned observation, never a raw field or error payload.
func classify(m measurement, configMatches, podReady bool) string {
	switch {
	case !m.PID1Stalwart || !m.UID2000:
		return "UNEXPECTED_RUNTIME_IDENTITY"
	case !configMatches:
		return "MOUNTED_CONFIGURATION_DIFFERS"
	case !m.CertificateReadable || !m.KeyReadable || !m.DataReadable || !m.DataWritable || !m.TemporaryWritable:
		return "REQUIRED_RUNTIME_INPUT_UNAVAILABLE"
	case !contains(m.WriteLocks, fmt.Sprintf("%s:%d", linuxDevice(m.LockDevice), m.LockInode)):
		return "DATASTORE_NOT_OBSERVED_OPEN"
	case m.RecoveryMode || m.RecoveryListeners > 0:
		return "UNEXPECTED_RECOVERY_MODE"
	case m.ManagementListeners == 0:
		return "MANAGEMENT_LISTENER_ABSENT"
	case m.LocalHealth != 200:
		return "LOCAL_HEALTH_NOT_READY"
	case !podReady:
		return "LOCAL_HEALTHY_KUBERNETES_UNREADY"
	default:
		return "OBSERVED_HEALTHY_SAMPLE"
	}
}

// contains compares complete kernel lock identities, including device and inode.
func contains(all []string, want string) bool {
	for _, value := range all {
		if value == want {
			return true
		}
	}
	return false
}

// decodeMeasurement requires one complete flat schema with no duplicate keys.
func decodeMeasurement(b []byte) (measurement, error) {
	var m measurement
	invalid := errors.New("invalid measurement")
	if len(b) == 0 || len(b) > maxOutput {
		return m, invalid
	}
	d := json.NewDecoder(bytes.NewReader(b))
	token, e := d.Token()
	if e != nil || token != json.Delim('{') {
		return m, invalid
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		key, e := d.Token()
		if e != nil {
			return m, invalid
		}
		name, ok := key.(string)
		if !ok {
			return m, invalid
		}
		if _, exists := fields[name]; exists {
			return m, invalid
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return m, invalid
		}
		fields[name] = value
	}
	if _, e = d.Token(); e != nil {
		return m, invalid
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return m, invalid
	}
	typ := reflect.TypeOf(m)
	if len(fields) != typ.NumField() {
		return m, invalid
	}
	for i := 0; i < typ.NumField(); i++ {
		if _, ok := fields[typ.Field(i).Tag.Get("json")]; !ok {
			return m, invalid
		}
	}
	strict := json.NewDecoder(bytes.NewReader(b))
	strict.DisallowUnknownFields()
	if strict.Decode(&m) != nil {
		return m, invalid
	}
	if !digestPattern.MatchString(m.ConfigSHA256) || m.LockInode == 0 || m.WriteLocks == nil || len(m.WriteLocks) > 256 ||
		m.ManagementListeners < 0 || m.ManagementListeners > 128 || m.RecoveryListeners < 0 || m.RecoveryListeners > 128 ||
		(m.LocalHealth != 0 && (m.LocalHealth < 100 || m.LocalHealth > 599)) {
		return m, invalid
	}
	for _, lock := range m.WriteLocks {
		if !lockPattern.MatchString(lock) {
			return m, invalid
		}
	}
	return m, nil
}

// bindPod refuses a different executable, image, public config mount or identity.
func bindPod(b []byte) (binding, bool, bool, error) {
	var p pod
	invalid := errors.New("invalid pod")
	if len(b) == 0 || len(b) > maxAPIOutput || json.Unmarshal(b, &p) != nil {
		return binding{}, false, false, invalid
	}
	if p.Metadata.Name != "private-mail-0" || p.Metadata.Namespace != "private-mail" || !uuidPattern.MatchString(p.Metadata.UID) || p.Metadata.ResourceVersion == "" ||
		p.Spec.NodeName == "" || p.Spec.ShareProcessNamespace || (len(p.Spec.Containers) != 1 && len(p.Spec.Containers) != 2) || len(p.Status.ContainerStatuses) != len(p.Spec.Containers) {
		return binding{}, false, false, invalid
	}
	c := p.Spec.Containers[0]
	if c.Name == "client-proxy" && len(p.Spec.Containers) == 2 {
		c = p.Spec.Containers[1]
	}
	if c.Name != "private-mail" || !reflect.DeepEqual(c.Command, []string{"/usr/local/bin/stalwart"}) ||
		!reflect.DeepEqual(c.Args, []string{"--config", "/etc/stalwart/config.json"}) || len(c.Env) != 0 || len(c.EnvFrom) != 0 {
		return binding{}, false, false, invalid
	}
	selector, ok := bindDatastoreMount(p, c)
	if !ok {
		return binding{}, false, false, invalid
	}
	s, ok := statusFor(p, "private-mail")
	if !ok || s.RestartCount < 0 {
		return binding{}, false, false, invalid
	}
	id := binding{UID: p.Metadata.UID, Node: p.Spec.NodeName, ContainerID: s.ContainerID, ImageID: s.ImageID,
		Restarts: s.RestartCount, StorageSelectorID: selector.containerID, V2Store: selector.v2}
	if selector.v2 {
		if !bindStoreMount(p, c, v2StoreRoot, v2Volume, v2Claim, false) {
			return binding{}, false, false, invalid
		}
		for _, volume := range p.Spec.Volumes {
			if volume.PersistentVolumeClaim != nil && volume.Name != v2Volume {
				return binding{}, false, false, invalid
			}
		}
		id.StorageMountBound = true
	} else if selector.containerID != "" {
		id.StorageMountBound = bindStoreMount(p, c, originalStoreRoot, "data", "email-data-encrypted", false)
	}
	if s.State.Running == nil {
		return id, false, s.Ready, nil
	}
	if s.ContainerID == "" || s.ImageID == "" {
		return binding{}, false, false, invalid
	}
	if _, e := time.Parse(time.RFC3339, s.State.Running.StartedAt); e != nil {
		return binding{}, false, false, invalid
	}
	id.StartedAt = s.State.Running.StartedAt
	proxyRunning, proxyReady, err := bindProxy(p, &id, c.Image)
	if err != nil {
		return binding{}, false, false, invalid
	}
	return id, proxyRunning, s.Ready && proxyReady, nil
}

// The startup probe measures the RocksDB lock on the exact claimed mount.
func bindStoreMount(p pod, c container, root, name, claim string, readOnly bool) bool {
	matches := 0
	for _, mount := range c.VolumeMounts {
		if strings.HasPrefix(mount.MountPath, root+"/") {
			return false
		}
		if mount.MountPath != root {
			continue
		}
		if mount.Name != name || mount.ReadOnly != readOnly || mount.SubPath != "" || mount.SubPathExpr != "" {
			return false
		}
		matches++
	}
	if matches != 1 {
		return false
	}
	claims := 0
	for _, volume := range p.Spec.Volumes {
		if volume.Name == name {
			pvc := volume.PersistentVolumeClaim
			if pvc == nil || pvc.ClaimName != claim || pvc.ReadOnly {
				return false
			}
			claims++
		}
	}
	return claims == 1
}

func bindDatastoreMount(p pod, c container) (storageSelection, bool) {
	for _, mount := range c.VolumeMounts {
		if mount.MountPath != "/etc/stalwart/config.json" || mount.SubPath != "config.json" || mount.SubPathExpr != "" || !mount.ReadOnly {
			continue
		}
		for _, volume := range p.Spec.Volumes {
			if volume.Name != mount.Name {
				continue
			}
			switch c.Image {
			case approvedImage:
				return storageSelection{}, volume.ConfigMap != nil && volume.ConfigMap.Name == "private-mail-datastore"
			case approvedRoutedImage:
				if volume.Name == "serving-storage" && volume.EmptyDir != nil &&
					volume.EmptyDir.Medium == "Memory" && volume.EmptyDir.SizeLimit == "1Mi" {
					return bindStorageSelector(p)
				}
			}
		}
	}
	return storageSelection{}, false
}

func bindStorageSelector(p pod) (storageSelection, bool) {
	writers := 0
	var selector storageSelection
	for _, init := range p.Spec.InitContainers {
		for _, mount := range init.VolumeMounts {
			if mount.Name != "serving-storage" || mount.ReadOnly {
				continue
			}
			if init.Name != "select-mail-store" || init.Image != approvedRoutedImage || mount.MountPath != "/store-selection" ||
				mount.SubPath != "" || mount.SubPathExpr != "" || len(init.Env) != 0 || len(init.EnvFrom) != 0 ||
				!reflect.DeepEqual(init.Command, []string{"/usr/bin/sh", "-c"}) || len(init.Args) != 1 || !bindStorageTemplate(p, init) {
				return storageSelection{}, false
			}
			switch hashBytes([]byte(init.Args[0])) {
			case approvedStorageSelectorSHA:
			case approvedV2StorageSelectorSHA:
				if !bindStoreMount(p, init, v2StoreRoot, v2Volume, v2Claim, true) {
					return storageSelection{}, false
				}
				selector.v2 = true
			default:
				return storageSelection{}, false
			}
			writers++
		}
	}
	if writers != 1 {
		return storageSelection{}, false
	}
	for _, status := range p.Status.InitContainerStatuses {
		if status.Name != "select-mail-store" {
			continue
		}
		state := status.State.Terminated
		if selector.containerID != "" || status.ContainerID == "" || status.ImageID == "" || state == nil ||
			state.ExitCode == nil || *state.ExitCode != 0 {
			return storageSelection{}, false
		}
		selector.containerID = status.ContainerID
	}
	return selector, selector.containerID != ""
}

func bindStorageTemplate(p pod, init container) bool {
	const path = "/etc/private-mail-datastore"
	matches := 0
	for _, mount := range init.VolumeMounts {
		if strings.HasPrefix(mount.MountPath, path+"/") {
			return false
		}
		if mount.MountPath != path {
			continue
		}
		if mount.Name != "datastore" || !mount.ReadOnly || mount.SubPath != "" || mount.SubPathExpr != "" {
			return false
		}
		matches++
	}
	if matches != 1 {
		return false
	}
	for _, volume := range p.Spec.Volumes {
		if volume.Name == "datastore" {
			source := volume.ConfigMap
			return source != nil && source.Name == "private-mail-datastore" && len(source.Items) == 0 && !source.Optional
		}
	}
	return false
}

// statusFor refuses duplicate identities, independent of Kubernetes list ordering.
func statusFor(p pod, name string) (containerStatus, bool) {
	var result containerStatus
	found := false
	for _, status := range p.Status.ContainerStatuses {
		if status.Name == name {
			if found {
				return containerStatus{}, false
			}
			result, found = status, true
		}
	}
	return result, found
}

// bindProxy admits only the declared adapter, with no environment or credential mounts.
func bindProxy(p pod, id *binding, image string) (bool, bool, error) {
	if len(p.Spec.Containers) == 1 {
		return true, true, nil
	}
	invalid := errors.New("invalid proxy")
	c := p.Spec.Containers[1]
	if p.Spec.Containers[0].Name == "client-proxy" {
		c = p.Spec.Containers[0]
	}
	if c.Name != "client-proxy" || c.Image != image ||
		!reflect.DeepEqual(c.Command, []string{"/usr/local/bin/caddy"}) ||
		!reflect.DeepEqual(c.Args, []string{"run", "--config", "/etc/email-client-proxy/Caddyfile", "--adapter", "caddyfile"}) ||
		len(c.Env) != 0 || len(c.EnvFrom) != 0 || len(c.VolumeMounts) != 1 {
		return false, false, invalid
	}
	m := c.VolumeMounts[0]
	if m.Name != "client-proxy-config" || m.MountPath != "/etc/email-client-proxy" || m.SubPath != "" || !m.ReadOnly {
		return false, false, invalid
	}
	matches := 0
	for _, v := range p.Spec.Volumes {
		if v.Name == m.Name && v.ConfigMap != nil && v.ConfigMap.Name == approvedProxyMap {
			matches++
		}
	}
	if matches != 1 {
		return false, false, invalid
	}
	s, ok := statusFor(p, "client-proxy")
	if !ok || s.RestartCount < 0 {
		return false, false, invalid
	}
	id.ProxyConfig, id.ProxyContainerID, id.ProxyImageID, id.ProxyRestarts = approvedProxyMap, s.ContainerID, s.ImageID, s.RestartCount
	if s.State.Running == nil {
		return false, s.Ready, nil
	}
	if s.ContainerID == "" || s.ImageID == "" {
		return false, false, invalid
	}
	if _, err := time.Parse(time.RFC3339, s.State.Running.StartedAt); err != nil {
		return false, false, invalid
	}
	id.ProxyStartedAt = s.State.Running.StartedAt
	return true, s.Ready, nil
}

// proxyConfiguration binds the public adapter contents as well as its named mount.
func proxyConfiguration(ctx context.Context, run executor, id binding) (metadata, error) {
	if id.ProxyConfig == "" {
		return metadata{}, nil
	}
	invalid := errors.New("invalid proxy configuration")
	if id.ProxyConfig != approvedProxyMap {
		return metadata{}, invalid
	}
	raw, err := request(ctx, run, "get", "configmap", approvedProxyMap, "-n", "private-mail", "-o", "json")
	var cm configMap
	if err != nil || len(raw) > maxAPIOutput || json.Unmarshal(raw, &cm) != nil ||
		cm.Metadata.Name != approvedProxyMap || cm.Metadata.Namespace != "private-mail" ||
		!uuidPattern.MatchString(cm.Metadata.UID) || cm.Metadata.ResourceVersion == "" ||
		len(cm.Data) != 1 || hashBytes([]byte(cm.Data["Caddyfile"])) != approvedProxyConfigSHA {
		return metadata{}, invalid
	}
	return cm.Metadata, nil
}

// readPublicMap rejects unknown configuration fields before hashing the mounted file.
func readPublicMap(b []byte) (configMap, error) {
	var cm configMap
	invalid := errors.New("invalid public config")
	if len(b) == 0 || len(b) > maxAPIOutput || json.Unmarshal(b, &cm) != nil {
		return cm, invalid
	}
	if cm.Metadata.Name != "private-mail-datastore" || cm.Metadata.Namespace != "private-mail" || !uuidPattern.MatchString(cm.Metadata.UID) || cm.Metadata.ResourceVersion == "" || len(cm.Data) != 1 || len(cm.Data["config.json"]) > 8192 {
		return cm, invalid
	}
	var actual, expected any
	if json.Unmarshal([]byte(cm.Data["config.json"]), &actual) != nil || json.Unmarshal([]byte(publicConfig), &expected) != nil || !reflect.DeepEqual(actual, expected) {
		return cm, invalid
	}
	return cm, nil
}

// request always uses one fixed workflow context and finite Kubernetes API deadlines.
func request(ctx context.Context, run executor, args ...string) ([]byte, error) {
	return run(ctx, append([]string{"--context", "admin@prod", "--request-timeout=10s"}, args...)...)
}

// collect permits one fixed exec only after a verified running identity is observed.
func collect(ctx context.Context, run executor, pause func(context.Context) error) (string, int) {
	unknown := func() (string, int) { return "INCONCLUSIVE", 3 }
	var before binding
	found := false
	for attempt := 0; attempt < 11; attempt++ {
		raw, e := request(ctx, run, "get", "pod", "private-mail-0", "-n", "private-mail", "-o", "json")
		if e != nil {
			return unknown()
		}
		id, running, _, e := bindPod(raw)
		if e != nil || (id.StorageSelectorID != "" && !id.StorageMountBound) {
			return unknown()
		}
		if running {
			before = id
			found = true
			break
		}
		if attempt < 10 && pause(ctx) != nil {
			return unknown()
		}
	}
	if !found {
		return unknown()
	}
	raw, e := request(ctx, run, "get", "configmap", "private-mail-datastore", "-n", "private-mail", "-o", "json")
	if e != nil {
		return unknown()
	}
	cm, e := readPublicMap(raw)
	if e != nil {
		return unknown()
	}
	probe := podProbe
	expectedConfig := cm.Data["config.json"]
	if before.V2Store {
		originalPath := originalStoreRoot + "/data"
		v2Path := v2StoreRoot + "/data"
		originalValue := strconv.Quote(originalPath)
		if strings.Count(expectedConfig, originalValue) != 1 {
			return unknown()
		}
		expectedConfig = strings.Replace(expectedConfig, originalValue, strconv.Quote(v2Path), 1)
		probe = strings.ReplaceAll(podProbe, originalPath, v2Path)
	}
	proxyBefore, e := proxyConfiguration(ctx, run, before)
	if e != nil {
		return unknown()
	}
	raw, e = request(ctx, run, "exec", "-n", "private-mail", "private-mail-0", "-c", "private-mail", "--", "/bin/bash", "--noprofile", "--norc", "-euo", "pipefail", "-c", probe)
	if e != nil {
		return unknown()
	}
	observed, e := decodeMeasurement(raw)
	if e != nil {
		return unknown()
	}
	raw, e = request(ctx, run, "get", "pod", "private-mail-0", "-n", "private-mail", "-o", "json")
	if e != nil {
		return unknown()
	}
	after, running, ready, e := bindPod(raw)
	if e != nil || !running || after != before {
		return unknown()
	}
	raw, e = request(ctx, run, "get", "configmap", "private-mail-datastore", "-n", "private-mail", "-o", "json")
	if e != nil {
		return unknown()
	}
	afterMap, e := readPublicMap(raw)
	if e != nil || afterMap.Metadata != cm.Metadata || !reflect.DeepEqual(afterMap.Data, cm.Data) {
		return unknown()
	}
	proxyAfter, e := proxyConfiguration(ctx, run, after)
	if e != nil || proxyAfter != proxyBefore {
		return unknown()
	}
	verdict := classify(observed, observed.ConfigSHA256 == hashBytes([]byte(expectedConfig)), ready)
	if verdict == "OBSERVED_HEALTHY_SAMPLE" {
		return verdict, 0
	}
	return verdict, 1
}

// runEntry enforces the workflow contract before any client or credential access.
func runEntry(ctx context.Context, env func(string) string, run executor, pause func(context.Context) error, out io.Writer) int {
	verdict, code := "INCONCLUSIVE", 3
	if env("GITHUB_REPOSITORY") == "devantler-tech/platform" && env("GITHUB_EVENT_NAME") == "workflow_dispatch" && env("GITHUB_REF") == "refs/heads/main" && env("GITHUB_RUN_ATTEMPT") == "1" && env("MAIL_STARTUP_CONFIRM") == "read-email-startup-state" {
		verdict, code = collect(ctx, run, pause)
	}
	line := fmt.Sprintf("MAIL_STARTUP_SAMPLE=%s\n", verdict)
	if n, e := io.WriteString(out, line); e != nil || n != len(line) {
		return 3
	}
	return code
}

type boundedBuffer struct {
	bytes.Buffer
	limit int
}

// Write refuses an oversized response rather than returning truncated evidence.
func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, errors.New("output bound")
	}
	return b.Buffer.Write(p)
}

// execute captures bounded stdout and suppresses all native error payloads.
func execute(ctx context.Context, args ...string) ([]byte, error) {
	return executeInput(ctx, nil, args...)
}

// executeInput keeps credential-bearing stdin out of arguments, files and output.
func executeInput(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdin = bytes.NewReader(input)
	limit := maxAPIOutput
	if len(args) > 3 && args[3] == "exec" {
		limit = maxOutput
		if input != nil {
			limit = maxAccessOutput
		}
	}
	out := &boundedBuffer{limit: limit}
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 3 * time.Second
	if e := cmd.Run(); e != nil {
		return nil, errors.New("client failed")
	}
	return out.Bytes(), nil
}

// wait observes a backoff interval without retrying a failed exec or API request.
func wait(ctx context.Context) error {
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// main gives the entire observation a finite five-minute lifetime.
func main() {
	if len(os.Args) == 2 && os.Args[1] == driftOperation {
		parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
		writer := []byte(os.Getenv(driftWriterEnv))
		_ = os.Unsetenv(driftWriterEnv)
		code := runDriftEntry(ctx, os.Getenv, writer, execute, executeInput, wait, time.Now, os.Stdout)
		cancel()
		stop()
		os.Exit(code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	var code int
	if os.Getenv("MAIL_INGRESS_CONFIRM") != "" {
		code = runIngressEntry(ctx, os.Getenv, execute, executeInput, wait, os.Stdout)
	} else if os.Getenv("MAIL_ACCESS_CONFIRM") != "" {
		code = runAccessEntry(ctx, os.Getenv, execute, executeInput, wait, os.Stdout)
	} else {
		code = runEntry(ctx, os.Getenv, execute, wait, os.Stdout)
	}
	cancel()
	os.Exit(code)
}
