// Command verify-mail-settings checks that the live mail server matches the
// Setting resources in Git. Their live spec must equal the manifest in this
// checkout, and their status must say that the server matches that spec. It
// reads those resources and the one Secret that holds the account names Flux
// fills into them, and prints no value of either. It never contacts the mail
// server, so the result is as old as the provider's last observation, normally
// at most its five-minute poll interval. A change made on the server since then
// is not seen. Git holds the account names only encrypted, so for them it shows
// that the server matches the deployed Secret, not that this Secret is current.
//
// Exit status, which is all the public log shows: 0 when every Setting in Git
// is deployed, observed and matches, 2 when that is unknown, 3 when the server
// only waits for a reload, and 10+n when at least one differs from the server.
// Then n is the place of the first one among the sorted manifests, so for status
// 15 this prints its name:
//
//	ls k8s/bases/infrastructure/stalwart/settings/setting-*.yaml | LC_ALL=C sort | sed -n 5p
//
// The names are public in Git. What differs, and every other one, stays encrypted.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"
)

const (
	operation = "verify-mail-settings"
	workflow  = "devantler-tech/platform/.github/workflows/" + operation + ".yaml@refs/heads/main"

	settingsDirectory = "k8s/bases/infrastructure/stalwart/settings"
	variablesFile     = "k8s/clusters/prod/bootstrap/config-map.yaml"
	settingsPath      = "/apis/stalwart.m.crossplane.io/v1alpha1/namespaces/private-mail/settings"
	namesPath         = "/api/v1/namespaces/flux-system/secrets/variables-private-mail"
	maxResponse       = 8 << 20
)

// accountName bounds a name. scripts/write-private-mail-variables.sh, which writes
// them, is stricter about dots.
var accountName = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,31}$`)

// errDiffers says the check ran in full and the mail server does not match.
var errDiffers = errors.New("the mail server does not match Git")

// differences is an errDiffers that knows which Setting to name first.
type differences struct {
	first        int // place among the sorted names, from 1; 0 when none differs in a value
	count, total int
}

func (d differences) Error() string {
	return fmt.Sprintf("%v: %d of %d Settings differ", errDiffers, d.count, d.total)
}

func (d differences) Is(target error) bool { return target == errDiffers }

const (
	exitUnknown = 2
	exitReload  = 3
	exitDiffers = 10
	// maxExit stays clear of the statuses a shell gives a stopped program.
	maxExit = 125
)

// exitStatus says in one number what the public log may show.
func exitStatus(err error) int {
	var found differences

	switch {
	case err == nil:
		return 0
	case !errors.As(err, &found):
		return exitUnknown
	case found.first == 0:
		return exitReload
	case exitDiffers+found.first > maxExit:
		return 1
	default:
		return exitDiffers + found.first
	}
}

type condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	ObservedGeneration int64  `json:"observedGeneration"`
}

type setting struct {
	Metadata struct {
		Name       string `json:"name"`
		Generation int64  `json:"generation"`
	} `json:"metadata"`
	Spec   map[string]any `json:"spec"`
	Status struct {
		Conditions []condition `json:"conditions"`
		AtProvider struct {
			Differs       []string `json:"differs"`
			ReloadPending bool     `json:"reloadPending"`
		} `json:"atProvider"`
	} `json:"status"`
}

type settingList struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	Items []setting `json:"items"`
}

func main() {
	err := run()
	if err == nil {
		return
	}

	fmt.Fprintln(os.Stderr, err)

	os.Exit(exitStatus(err))
}

func run() error {
	kubeconfig := os.Getenv("KUBECONFIG")
	if len(os.Args) != 1 || kubeconfig == "" || os.Getenv("GITHUB_WORKFLOW_REF") != workflow ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		os.Getenv("PROD_OPERATION") != operation || os.Getenv("PROD_OPERATION_CONFIRM") != operation {
		return errors.New("the mail settings check requires its protected first-attempt dispatch")
	}

	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}

	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return errors.New("production Kubernetes transport unavailable")
	}

	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	names, err := readNames(ctx, client, config.Host)
	if err != nil {
		return err
	}

	want, err := declared(settingsDirectory, variablesFile, names)
	if err != nil {
		return err
	}

	live, err := read(ctx, client, config.Host)
	if err != nil {
		return err
	}

	return verify(want, live, os.Stdout)
}

// specDefaults are the fields the Setting CRD fills in when a manifest leaves
// them out. managementPolicies says whether the provider may write.
func specDefaults() map[string]any {
	return map[string]any{
		"managementPolicies": []any{"*"},
		"providerConfigRef":  map[string]any{"kind": "ClusterProviderConfig", "name": "default"},
	}
}

// declared returns the full spec of every Setting in Git by name, with the
// variables Flux fills in there: the domain and the private account names. A
// Setting that uses another variable does not equal its live spec, so it is
// reported as unknown until this reads it too.
func declared(directory, variables string, names map[string]string) (map[string]map[string]any, error) {
	raw, err := os.ReadFile(variables)
	if err != nil {
		return nil, errors.New("no production variables found")
	}

	var config struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(raw, &config); err != nil || config.Data["domain"] == "" {
		return nil, errors.New("the production variables name no domain")
	}

	files, err := filepath.Glob(filepath.Join(directory, "setting-*.yaml"))
	if err != nil || len(files) == 0 {
		return nil, errors.New("no Setting manifests found")
	}

	pairs := []string{"${domain}", config.Data["domain"]}
	for key, value := range names {
		pairs = append(pairs, "${"+key+"}", value)
	}

	filled := strings.NewReplacer(pairs...)
	settings := make(map[string]map[string]any, len(files))

	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", filepath.Base(file), err)
		}

		var manifest struct {
			Kind string `json:"kind"`
			setting
		}

		raw = []byte(filled.Replace(string(raw)))
		if err := yaml.Unmarshal(raw, &manifest, exactNumbers); err != nil || manifest.Kind != "Setting" ||
			manifest.Metadata.Name == "" || manifest.Spec["forProvider"] == nil {
			return nil, fmt.Errorf("%s is not a Setting", filepath.Base(file))
		}

		if settings[manifest.Metadata.Name] != nil {
			return nil, fmt.Errorf("%s repeats a name", filepath.Base(file))
		}

		spec := specDefaults()
		maps.Copy(spec, manifest.Spec)
		settings[manifest.Metadata.Name] = spec
	}

	return settings, nil
}

// exactNumbers keeps numbers as written: two large integers can round to the
// same float64, and would then compare as equal.
func exactNumbers(decoder *json.Decoder) *json.Decoder {
	decoder.UseNumber()

	return decoder
}

// get decodes the object at path into v. Its errors carry no content.
func get(ctx context.Context, client *http.Client, host, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(host, "/")+path, nil)
	if err != nil {
		return errors.New("could not construct the request")
	}

	req.Header.Set("Accept", "application/json")

	response, err := client.Do(req)
	if err != nil {
		return errors.New("no answer")
	}
	// Closing releases the transport. The result comes from the decoded body.
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}

	if exactNumbers(json.NewDecoder(io.LimitReader(response.Body, maxResponse))).Decode(v) != nil {
		return errors.New("the answer is incomplete")
	}

	return nil
}

func read(ctx context.Context, client *http.Client, host string) ([]setting, error) {
	var list settingList
	if err := get(ctx, client, host, settingsPath, &list); err != nil {
		return nil, fmt.Errorf("could not read the Settings: %w", err)
	}

	if list.Kind != "SettingList" || list.Metadata.Continue != "" {
		return nil, errors.New("the Setting list is incomplete")
	}

	return list.Items, nil
}

// readNames returns the private account names by the variable that Flux fills
// them in for.
func readNames(ctx context.Context, client *http.Client, host string) (map[string]string, error) {
	var secret struct {
		Kind string            `json:"kind"`
		Data map[string][]byte `json:"data"`
	}
	if err := get(ctx, client, host, namesPath, &secret); err != nil {
		return nil, fmt.Errorf("could not read the account names: %w", err)
	}

	names := make(map[string]string, len(secret.Data))

	for _, key := range []string{"private_mail_administrator", "private_mail_agent", "private_mail_maintainer"} {
		if secret.Kind != "Secret" || !accountName.Match(secret.Data[key]) {
			return nil, fmt.Errorf("the account name %s is missing or invalid", key)
		}

		names[key] = string(secret.Data[key])
	}

	return names, nil
}

// verify compares the live Settings with those in Git. Anything it cannot
// tell outranks a difference: a partial answer is not a result.
func verify(want map[string]map[string]any, live []setting, output io.Writer) error {
	var unknown, different []string

	first := 0

	byName := make(map[string]setting, len(live))
	for _, item := range live {
		byName[item.Metadata.Name] = item
		if want[item.Metadata.Name] == nil {
			unknown = append(unknown, item.Metadata.Name+": not in Git")
		}
	}

	for place, name := range slices.Sorted(maps.Keys(want)) {
		item, found := byName[name]

		switch observed := item.Status.AtProvider; {
		case !found:
			unknown = append(unknown, name+": not in the cluster")
		case !reflect.DeepEqual(item.Spec, want[name]):
			unknown = append(unknown, name+": the cluster has another spec than Git")
		case !current(item, "Synced") || !current(item, "Ready"):
			unknown = append(unknown, name+": not observed")
		case len(observed.Differs) != 0:
			different = append(different, name+": differs in "+strings.Join(observed.Differs, ", "))

			if first == 0 {
				first = place + 1
			}
		case observed.ReloadPending:
			different = append(different, name+": waits for a reload")
		}
	}

	for _, line := range append(slices.Clone(unknown), different...) {
		if _, err := fmt.Fprintln(output, line); err != nil {
			return fmt.Errorf("write the result: %w", err)
		}
	}

	switch {
	case len(want) == 0 || len(unknown) != 0:
		return fmt.Errorf("%d of %d Settings are unknown", len(unknown), len(want))
	case len(different) != 0:
		return differences{first: first, count: len(different), total: len(want)}
	}

	if _, err := fmt.Fprintf(output, "All %d Settings matched the mail server when last observed.\n", len(want)); err != nil {
		return fmt.Errorf("write the result: %w", err)
	}

	return nil
}

// current reports whether a condition is true for the Setting's present spec.
// The provider sets Ready itself, without a generation. Synced carries one.
func current(item setting, conditionType string) bool {
	return slices.ContainsFunc(item.Status.Conditions, func(c condition) bool {
		return c.Type == conditionType && c.Status == "True" &&
			(c.ObservedGeneration == 0 && conditionType == "Ready" || c.ObservedGeneration == item.Metadata.Generation)
	})
}
