package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/devantler-tech/platform/internal/maildrift"
)

// A normal administration Service must never select the recovery listener.
// Stalwart's supported recovery override changes its port, not its bind address.
const bootstrapRecoveryPort = "18080"

type bootstrapRuntime struct {
	agentRotationStagingDir            string
	agentRotationRecoverable           bool
	agentRotationStaged                *bool
	agentRotationRetirementDir         string
	agentRotationRetired               *bool
	server, cli, url, dataDir          string
	applicationFile, applicationDigest string
	serverArgs                         []string
	serverFiles                        []*os.File
	startup, shutdown                  time.Duration
	proxyClientIP                      *bool
	mailProxySource                    string
	portalBookingAvailability          *bool
	portalBookingEnrollmentDir         string
	portalBookingEnrollmentStage       *string
	bookkeeperEnrollment               *bookkeeperEnrollmentRun
	driftWriterUntil                   string
	driftWriterStaged                  *bool
	names                              deploymentNames
}

// bootstrapCommand runs the bounded bootstrap lifecycle using private file inputs.
func bootstrapCommand(args []string, log io.Writer) int {
	f := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	agentRotation := f.String("agent-rotation-staging-dir", "", "memory-backed staging directory for an agent app-password replacement")
	agentRotationRecoverable := f.Bool("agent-rotation-recoverable", false, "seal the staged agent replacement to its approved recovery recipient")
	agentRetirement := f.String("agent-rotation-retirement-dir", "", "private memory-backed directory containing the promoted agent retirement ticket")
	var agentRotationStaged bool
	var agentRotationRetired bool
	dir := f.String("input-dir", "/etc/private-mail", "mounted private inputs")
	var proxy proxyOption
	f.Var(&proxy, "proxy-client-ip", "explicit deployment transport override")
	var mailProxy mailProxySourceOption
	f.Var(&mailProxy, "mail-proxy-source", "private IPv4 address of the mail load balancer")
	var names deploymentNames
	names.register(f)
	bookingAvailability := f.Bool("portal-booking-availability", false, "share free/busy and prove access to the selected booking calendar")
	bookingEnrollment := f.String("portal-booking-enrollment-dir", "", "private staging directory for a new portal credential")
	bookkeeperEnrollmentDir := f.String("bookkeeper-sandbox-enrollment-dir", "", "private staging directory for a Bookkeeper sandbox credential")
	bookkeeperFixture := f.Bool("bookkeeper-sandbox-fixture", false, "import the fictional receipt once into the enrolled Bookkeeper sandbox")
	if f.Parse(args) != nil || f.NArg() != 0 || !filepath.IsAbs(*dir) ||
		(*bookingEnrollment != "" && (!*bookingAvailability || !filepath.IsAbs(*bookingEnrollment))) ||
		(*bookkeeperEnrollmentDir != "" && (!names.bookkeeperSandboxMailbox || !filepath.IsAbs(*bookkeeperEnrollmentDir))) ||
		(*bookkeeperFixture && *bookkeeperEnrollmentDir == "") {
		_, _ = fmt.Fprintln(log, "Email bootstrap refused invalid arguments.")
		return 2
	}
	if (*agentRotation != "" && !filepath.IsAbs(*agentRotation)) || (*agentRotationRecoverable && *agentRotation == "") ||
		(*agentRetirement != "" && (!filepath.IsAbs(*agentRetirement) || *agentRotation != "")) {
		_, _ = fmt.Fprintln(log, "Email bootstrap refused invalid arguments.")
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, timeout := context.WithTimeout(ctx, 5*time.Minute)
	defer timeout()
	var bookingAvailabilityVerified *bool
	if *bookingAvailability {
		bookingAvailabilityVerified = new(bool)
	}
	bookingEnrollmentStage := "availability"
	var bookkeeperEnrollment *bookkeeperEnrollmentRun
	if *bookkeeperEnrollmentDir != "" {
		bookkeeperEnrollment = &bookkeeperEnrollmentRun{dir: *bookkeeperEnrollmentDir, fixture: *bookkeeperFixture}
	}
	var driftWriterStaged bool
	driftWriterUntil := os.Getenv(maildrift.WriterUntilEnv)
	runtime := bootstrapRuntime{
		agentRotationStagingDir: *agentRotation, agentRotationRecoverable: *agentRotationRecoverable, agentRotationStaged: &agentRotationStaged,
		agentRotationRetirementDir: *agentRetirement, agentRotationRetired: &agentRotationRetired,
		server: "/usr/local/bin/stalwart", cli: "/usr/local/bin/stalwart-cli", url: "http://127.0.0.1:" + bootstrapRecoveryPort,
		dataDir: "/var/lib/stalwart", serverArgs: []string{"--config", "/etc/stalwart/config.json"},
		startup: 2 * time.Minute, shutdown: 30 * time.Second,
		proxyClientIP: proxy.value, mailProxySource: mailProxy.value, names: names, portalBookingAvailability: bookingAvailabilityVerified,
		portalBookingEnrollmentDir: *bookingEnrollment, portalBookingEnrollmentStage: &bookingEnrollmentStage,
		bookkeeperEnrollment: bookkeeperEnrollment,
		driftWriterUntil:     driftWriterUntil, driftWriterStaged: &driftWriterStaged,
	}
	if err := bootstrap(ctx, *dir, runtime); err != nil {
		_, _ = fmt.Fprintln(log, "Email bootstrap failed; serving must remain stopped.", err)
		return 2
	}
	if bookingAvailabilityVerified != nil {
		verdict := "UNVERIFIED"
		if *bookingAvailabilityVerified {
			verdict = "VERIFIED"
		}
		if _, err := fmt.Fprintf(log, "PORTAL_BOOKING_AVAILABILITY=%s\n", verdict); err != nil {
			return 2
		}
	}
	if *bookingEnrollment != "" {
		verdict := "UNVERIFIED stage=" + bookingEnrollmentStage
		if bookingEnrollmentStage == bookingEnrollmentStaged {
			verdict = "STAGED"
		}
		if _, err := fmt.Fprintf(log, "PORTAL_BOOKING_ENROLLMENT=%s\n", verdict); err != nil {
			return 2
		}
	}
	if bookkeeperEnrollment != nil {
		verdict := "UNVERIFIED"
		if bookkeeperEnrollment.staged {
			verdict = "STAGED"
		}
		if _, err := fmt.Fprintf(log, "BOOKKEEPER_SANDBOX_ENROLLMENT=%s\n", verdict); err != nil {
			return 2
		}
	}
	if bookkeeperEnrollment != nil && bookkeeperEnrollment.fixture {
		verdict := "UNVERIFIED"
		if bookkeeperEnrollment.fixtureVerified {
			verdict = "VERIFIED"
		}
		if _, err := fmt.Fprintf(log, "BOOKKEEPER_SANDBOX_FIXTURE=%s\n", verdict); err != nil {
			return 2
		}
	}

	if driftWriterUntil != "" {
		verdict := "UNVERIFIED"
		if driftWriterStaged {
			verdict = "STAGED"
		}
		if _, err := fmt.Fprintf(log, "MAIL_DRIFT_WRITER=%s\n", verdict); err != nil {
			return 2
		}
	}
	if *agentRotation != "" {
		verdict := "UNVERIFIED"
		if agentRotationStaged {
			verdict = "STAGED"
		}
		if _, err := fmt.Fprintf(log, "AGENT_MAIL_ENROLLMENT=%s\n", verdict); err != nil {
			return 2
		}
	}
	if *agentRetirement != "" {
		verdict := "UNVERIFIED"
		if agentRotationRetired {
			verdict = "VERIFIED"
		}
		if _, err := fmt.Fprintf(log, "AGENT_MAIL_RETIREMENT=%s\n", verdict); err != nil {
			return 2
		}
	}
	if _, err := fmt.Fprintln(log, "Email configuration verified; recovery process stopped."); err != nil {
		return 2
	}
	return 0
}

type boundedOutput struct{ bytes.Buffer }

// Write retains only the configured amount of bootstrap diagnostics.
func (b *boundedOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 1048576 {
		return 0, errConfiguration
	}
	return b.Buffer.Write(p)
}

// The initializer owns this child, waits for it to flush, and never launches a
// serving process. Kubernetes may start the separate server only on exit zero.
func bootstrap(ctx context.Context, inputDir string, runtime bootstrapRuntime) (result error) {
	v, err := loadDeploymentInputs(inputDir, runtime.names)
	if err != nil {
		return errConfiguration
	}
	if runtime.proxyClientIP != nil {
		v.UseProxyClientIP = *runtime.proxyClientIP
	}
	v.mailProxySource = runtime.mailProxySource
	var bookingCalendar string
	var bookingProofStart time.Time
	if runtime.portalBookingAvailability != nil && v.portalBookingAccount {
		raw, err := privateInput(inputDir, "portal-booking-source-calendar", 13)
		proof, proofErr := privateInput(inputDir, "portal-booking-proof-start", int64(len("2006-01-02T15:04:05Z")))
		start, parseErr := time.Parse(time.RFC3339, string(proof))
		if err == nil && jmapIDPattern.Match(raw) && proofErr == nil && parseErr == nil &&
			string(proof) == bookingAccessProofStart && start.Add(bookingAccessProofDuration).Before(time.Now()) {
			bookingCalendar = string(raw)
			bookingProofStart = start
		}
	}
	profile, err := schemaFor(v.RuntimeVersion)
	if err != nil {
		return errConfiguration
	}
	if verifyRuntimeTools(ctx, runtime, profile) != nil {
		return fmt.Errorf("tool versions: %w", errConfiguration)
	}
	if runtime.applicationFile == "" {
		runtime.applicationDigest, err = pinnedApplicationDigestFor(v.RuntimeVersion)
		if err != nil {
			return errConfiguration
		}
		runtime.applicationFile = applicationAssetPath(runtime.applicationDigest)
	}
	if verifyApplicationAsset(runtime.applicationFile, runtime.applicationDigest) != nil {
		return errConfiguration
	}
	lock, err := os.OpenFile(filepath.Join(runtime.dataDir, ".private-mail-bootstrap.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return errConfiguration
	}
	defer func() {
		if lock.Close() != nil {
			result = errConfiguration
		}
	}()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errConfiguration
	}
	defer func() {
		if syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) != nil {
			result = errConfiguration
		}
	}()
	release, err := lockVolume(runtime.dataDir)
	if err != nil {
		return errConfiguration
	}
	defer release()
	if verifyMigrated(runtime.dataDir, profile, runtime.names.migratedStore) != nil || verifyStoreGeneration(runtime.dataDir, profile) != nil {
		return fmt.Errorf("store generation: %w", errConfiguration)
	}
	work, err := os.MkdirTemp("", "private-mail-bootstrap-")
	if err != nil {
		return errConfiguration
	}
	defer func() {
		if os.RemoveAll(work) != nil {
			result = errConfiguration
		}
	}()
	planPath := filepath.Join(work, "plan.ndjson")
	m := recoveryManagement(runtime.url, rand.Text())
	stop, err := startRecovery(ctx, runtime, m, work)
	if err != nil {
		return errConfiguration
	}
	defer func() {
		if stop() != nil {
			result = errConfiguration
		}
	}()
	request, err := inventoryRequestFor(v.RuntimeVersion)
	if err != nil {
		return errConfiguration
	}
	inventory, err := m.request(ctx, "/jmap", request)
	if err != nil || validateInventoryFor(inventory, v.RuntimeVersion) != nil || validateRecipientOwnership(inventory, v) != nil {
		return fmt.Errorf("initial inventory: %w", errConfiguration)
	}
	v.nativeOIDCInstalled = observesNativeOIDC(inventory)
	v.accountIDs, v.domainID, err = managedAccountIDs(inventory, v)
	if err != nil {
		return fmt.Errorf("initial inventory: %w", errConfiguration)
	}
	creatingMaintainer := v.accountIDs[v.Maintainer] == ""
	plan, err := render(v)
	if err != nil || os.WriteFile(planPath, plan, 0600) != nil {
		return errConfiguration
	}
	if profile.v1 {
		changed, err := m.selectLocalDirectory(ctx)
		if err != nil {
			return fmt.Errorf("recovery directory: %w", errConfiguration)
		}
		if changed {
			if stop() != nil {
				return fmt.Errorf("recovery directory shutdown: %w", errConfiguration)
			}
			next, err := startRecovery(ctx, runtime, m, work)
			if err != nil {
				return fmt.Errorf("recovery directory restart: %w", errConfiguration)
			}
			stop = next
		}
	}
	applyCtx, applyCancel := context.WithTimeout(ctx, time.Minute)
	defer applyCancel()
	cli := exec.CommandContext(applyCtx, runtime.cli, "apply", "--file", planPath, "--json")
	cli.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + work, "TMPDIR=" + work,
		"STALWART_URL=" + runtime.url, "STALWART_USER=bootstrap", "STALWART_PASSWORD=" + m.password}
	var output boundedOutput
	cli.Stdout, cli.Stderr, cli.WaitDelay = &output, io.Discard, 5*time.Second
	if cli.Run() != nil || validateApply(plan, output.Bytes()) != nil {
		return fmt.Errorf("native apply: %w", errConfiguration)
	}
	if m.verify(ctx, plan) != nil {
		return fmt.Errorf("policy readback: %w", errConfiguration)
	}
	// Older spam rules are no reason to keep mail stopped, so a refusal is not one either.
	// The next start asks again.
	_ = m.updateSpamRules(ctx, profile)
	// Recovery intentionally authenticates only the recovery administrator.
	// Normal account authentication is proved after this process has stopped.
	inventory, err = m.request(ctx, "/jmap", request)
	if err != nil || validateInventoryFor(inventory, v.RuntimeVersion) != nil || validateRecipientOwnership(inventory, v) != nil {
		return errConfiguration
	}
	// The initial plan denies every upload when there is no verified account ID.
	// Bind the newly created maintainer before the first normal server starts.
	if creatingMaintainer || bookingCalendar != "" || runtime.bookkeeperEnrollment != nil {
		accounts, _, err := managedAccountIDs(inventory, v)
		if err != nil {
			return errConfiguration
		}
		if creatingMaintainer && m.bindMaintainerUpload(ctx, accounts[v.Maintainer]) != nil {
			return fmt.Errorf("maintainer upload readback: %w", errConfiguration)
		}
		// Calendar drift blocks the portal's booking check. Email can serve as
		// soon as its own configuration and recovery shutdown are verified.
		if bookingCalendar != "" {
			owner, booking := accounts[v.Maintainer], accounts[portalBookingName]
			_, _, accessErr := m.bookingAvailability(ctx, owner, booking, bookingCalendar)
			*runtime.portalBookingAvailability = accessErr == nil &&
				m.reconcileBookingWorkingHours(ctx, owner) == nil &&
				m.reconcileBookingAvailability(ctx, owner, booking, bookingCalendar) == nil
			if *runtime.portalBookingAvailability && runtime.portalBookingEnrollmentDir != "" {
				*runtime.portalBookingEnrollmentStage = m.enrollPortalBooking(ctx, runtime.portalBookingEnrollmentDir,
					v.webHostname, v.Domain, owner, booking, bookingProofStart)
			}
		}
		if enrollment := runtime.bookkeeperEnrollment; enrollment != nil && v.bookkeeperSandboxMailbox {
			account := accounts[bookkeeperSandboxName]
			enrollment.staged = m.enrollBookkeeperSandbox(ctx, enrollment.dir, v.webHostname, v.Domain,
				account) == nil
			if enrollment.staged && enrollment.fixture && profile.v1 {
				enrollment.fixtureVerified = m.seedBookkeeperFixture(ctx, enrollment.dir, account) == nil
			}
		}
	}
	if runtime.driftWriterUntil != "" && runtime.driftWriterStaged != nil {
		accounts, _, err := managedAccountIDs(inventory, v)
		*runtime.driftWriterStaged = profile.v1 && err == nil &&
			m.stageDriftWriter(ctx, accounts[v.Administrator], runtime.driftWriterUntil, time.Now()) == nil
	}
	if runtime.agentRotationStagingDir != "" && runtime.agentRotationStaged != nil && profile.v1 {
		accounts, _, err := managedAccountIDs(inventory, v)
		if err == nil {
			stageCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			address, account := v.Agent+"@"+v.Domain, accounts[v.Agent]
			if runtime.agentRotationRecoverable {
				*runtime.agentRotationStaged = m.stageRecoverableAgentRotation(stageCtx, inputDir, runtime.agentRotationStagingDir,
					runtime.dataDir, address, account) == nil
			} else {
				*runtime.agentRotationStaged = m.stageAgentRotation(stageCtx, inputDir, runtime.agentRotationStagingDir,
					address, account) == nil
			}
			cancel()
		}
	}
	if runtime.agentRotationRetirementDir != "" && runtime.agentRotationRetired != nil && profile.v1 {
		accounts, _, err := managedAccountIDs(inventory, v)
		if err == nil {
			retireCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			*runtime.agentRotationRetired = m.retireAgentRotation(retireCtx, runtime.agentRotationRetirementDir,
				runtime.dataDir, v.Agent+"@"+v.Domain, accounts[v.Agent]) == nil
			cancel()
		}
	}
	// A successful configuration cannot mask an early child exit or a forced
	// kill. A clean, bounded shutdown is the final promotion barrier.
	return stop()
}

func (m management) bindMaintainerUpload(ctx context.Context, id string) error {
	if !jmapIDPattern.MatchString(id) {
		return errConfiguration
	}
	fields := map[string]any{"allowedEndpoints": uploadRule(id)}
	result, err := m.call(ctx, "Http", "set", map[string]any{
		"update": map[string]any{"singleton": fields},
	})
	if err != nil {
		return err
	}
	updated, ok := result["updated"].(map[string]any)
	if _, present := updated["singleton"]; !ok || !present || len(updated) != 1 || result["notUpdated"] != nil {
		return errConfiguration
	}
	return m.verifyOperation(ctx, operation{Type: "update", Object: "Http", Value: fields}, nil)
}

func recoveryManagement(url, password string) management {
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext, DisableKeepAlives: true}
	return management{client: &http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, url: url, password: password}
}

// startRecovery starts the server for its recovery administrator and waits until it is
// ready. The caller owns the process and stops it with the result, which
// says each time whether it ended cleanly.
func startRecovery(ctx context.Context, runtime bootstrapRuntime, m management, work string) (_ func() error, err error) {
	// Refuse an already active management service. Together with the exclusive
	// volume lock, child liveness and RocksDB locking this fences accidental reuse.
	probe, err := http.NewRequestWithContext(ctx, http.MethodGet, runtime.url+"/healthz/ready", nil)
	if err != nil {
		return nil, errConfiguration
	}
	if response, probeErr := m.client.Do(probe); probeErr == nil {
		_ = response.Body.Close()
		return nil, errConfiguration
	}
	child := exec.Command(runtime.server, runtime.serverArgs...)
	child.ExtraFiles = runtime.serverFiles
	child.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + work, "TMPDIR=" + work,
		"STALWART_RECOVERY_MODE=1", "STALWART_RECOVERY_MODE_PORT=" + bootstrapRecoveryPort,
		"STALWART_RECOVERY_ADMIN=bootstrap:" + m.password}
	// Native diagnostics may include credentials or private configuration.
	child.Stdout, child.Stderr = io.Discard, io.Discard
	if child.Start() != nil {
		return nil, errConfiguration
	}
	done := make(chan error, 1)
	// Closed, so that a second look at an ended process does not wait.
	go func() { done <- child.Wait(); close(done) }()
	stop := sync.OnceValue(func() error { return stopOwned(child, done, runtime.shutdown) })
	defer func() {
		if err != nil {
			_ = stop()
		}
	}()
	ready, cancel := context.WithTimeout(ctx, runtime.startup)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return nil, errConfiguration
		case <-ready.Done():
			return nil, errConfiguration
		case <-ticker.C:
			if _, err = m.request(ready, "/healthz/ready", nil); err == nil {
				goto prepared
			}
		}
	}
prepared:
	select {
	case <-done:
		return nil, errConfiguration
	default:
	}
	return stop, nil
}

// stopOwned terminates the bootstrap child within the cleanup grace period.
func stopOwned(child *exec.Cmd, done <-chan error, grace time.Duration) error {
	select {
	case <-done:
		return errConfiguration
	default:
	}
	if child.Process.Signal(syscall.SIGTERM) != nil {
		_ = child.Process.Kill()
		<-done
		return errConfiguration
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return errConfiguration
		}
		return nil
	case <-timer.C:
		_ = child.Process.Kill()
		<-done
		return errConfiguration
	}
}
