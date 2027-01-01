package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // the customer's days are Danish days, on every machine

	"gopkg.in/yaml.v3"
)

const (
	recordPath = "scripts/offboard-hosted-project/ended.yaml"
	// A last day longer ago than this is taken for a mistyped year.
	oldestLastDay = 90
)

// ending is one project whose hosting has ended.
type ending struct {
	Project           string `yaml:"project"`
	LastDay           string `yaml:"lastDay"`
	DeletionRequested string `yaml:"deletionRequested"`
	// Where its databases are backed up. A place is known only while the project is in Git.
	Backups []string `yaml:"backups"`
}

var backupPath = regexp.MustCompile(`^s3://[^/ $]+/[^ $]*[^/ $]$`)

func denmark() *time.Location {
	location, err := time.LoadLocation("Europe/Copenhagen")
	if err != nil {
		panic(err) // embedded above
	}
	return location
}

func date(value string) (time.Time, error) {
	return time.ParseInLocation(time.DateOnly, value, denmark())
}

func parseEnded(data []byte) ([]ending, error) {
	var record struct {
		Projects []ending `yaml:"projects"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&record); err != nil {
		return nil, fmt.Errorf("read the record of ended projects: %w", err)
	}
	seen := map[string]bool{}
	for _, e := range record.Projects {
		if !projectName.MatchString(e.Project) || seen[e.Project] {
			return nil, fmt.Errorf("the record of ended projects has a wrong or repeated name %q", e.Project)
		}
		seen[e.Project] = true
		for _, path := range e.Backups {
			if !backupPath.MatchString(path) {
				return nil, fmt.Errorf("%s: %q is not a place for backups", e.Project, path)
			}
		}
		if _, err := date(e.LastDay); err != nil {
			return nil, fmt.Errorf("%s: lastDay is not a date", e.Project)
		}
		if _, err := date(e.DeletionRequested); e.DeletionRequested != "" && err != nil {
			return nil, fmt.Errorf("%s: deletionRequested is not a date", e.Project)
		}
	}
	return record.Projects, nil
}

func endingOf(projects []ending, project string) (ending, bool) {
	i := slices.IndexFunc(projects, func(e ending) bool { return e.Project == project })
	if i < 0 {
		return ending{}, false
	}
	return projects[i], true
}

// firstDay is the first day on which the data may go. The customer can ask for a copy for 30
// days after the last day of hosting, and the 30th day is still theirs.
func (e ending) firstDay() time.Time {
	last, _ := date(e.LastDay)
	return last.AddDate(0, 0, exportDays+1)
}

// mayGo returns why the data may not go yet, or nil.
func (e ending) mayGo(now time.Time) error {
	if requested, err := date(e.DeletionRequested); err == nil {
		if last, _ := date(e.LastDay); now.Before(last.AddDate(0, 0, 1)) {
			return fmt.Errorf("%s, the last day of %s, is not over yet", e.LastDay, e.Project)
		}
		if now.Before(requested) {
			return fmt.Errorf("the customer asked for the deletion on %s, which is in the future", e.DeletionRequested)
		}
		return nil
	}
	if first := e.firstDay(); now.Before(first) {
		return fmt.Errorf("the customer can ask for a copy until %s, so nothing of %s may go before %s", first.AddDate(0, 0, -1).Format(time.DateOnly), e.Project, first.Format(time.DateOnly))
	}
	return nil
}

// revision is what guard compares: the rendered apps and the record of ended projects.
type revision struct {
	objects map[string]map[string]int // project → kind of data → how many
	offline map[string]bool           // projects with the policy that takes them offline
	domains map[string]bool           // approval or generated resources still present
	backups map[string][]string       // namespace → where its databases are backed up
	ended   []ending
}

type rendered struct {
	Kind     string `yaml:"kind"`
	API      string `yaml:"apiVersion"`
	Metadata struct {
		Name      string            `yaml:"name"`
		Namespace string            `yaml:"namespace"`
		Labels    map[string]string `yaml:"labels"`
	} `yaml:"metadata"`
	Spec struct {
		Name          string `yaml:"name"`
		HostedDomain  any    `yaml:"hostedDomain"` // The entire declaration must be gone.
		Configuration struct {
			DestinationPath string `yaml:"destinationPath"`
		} `yaml:"configuration"`
	} `yaml:"spec"`
}

func readRevision(manifests, record []byte) (revision, error) {
	ended, err := parseEnded(record)
	if err != nil {
		return revision{}, err
	}
	r := revision{
		objects: map[string]map[string]int{}, offline: map[string]bool{},
		domains: map[string]bool{}, backups: map[string][]string{}, ended: ended,
	}
	var all []rendered
	decoder := yaml.NewDecoder(bytes.NewReader(manifests))
	for {
		var object rendered
		err := decoder.Decode(&object)
		if errors.Is(err, io.EOF) {
			break
		}
		// spec.name has another shape in some kinds. The other fields are still read.
		var shape *yaml.TypeError
		if err != nil && !errors.As(err, &shape) {
			return revision{}, fmt.Errorf("read the rendered manifests: %w", err)
		}
		all = append(all, object)
	}
	// A hosted project is a Tenant, or a namespace with the label of one. A preview is not.
	for _, o := range all {
		if o.Kind == "Tenant" && o.Metadata.Name != o.Spec.Name+"-dev" {
			r.objects[o.Spec.Name] = map[string]int{}
		}
		if by := o.Metadata.Labels["app.kubernetes.io/managed-by"]; o.Kind == "Namespace" && (by == "kro" || by == "ksail") {
			r.objects[o.Metadata.Name] = map[string]int{}
		}
	}
	if len(all) == 0 {
		return revision{}, errors.New("the rendered manifests are empty")
	}
	for _, o := range all {
		kind, project := o.Kind, o.Metadata.Namespace
		if owner, ok := o.Metadata.Labels["platform.devantler.tech/hosted-project"]; ok {
			r.domains[owner] = true
		}
		if kind == "Namespace" && o.Metadata.Labels["platform.devantler.tech/hosted-domain"] != "" {
			r.domains[o.Metadata.Name] = true
		}
		if kind == "Tenant" && o.Spec.HostedDomain != nil {
			r.domains[o.Spec.Name] = true
		}
		switch {
		case kind == "Tenant" && o.Metadata.Name != o.Spec.Name+"-dev":
			project = o.Spec.Name
		case kind == "Namespace":
			project = o.Metadata.Name
		case kind == "Cluster" && strings.HasPrefix(o.API, "postgresql.cnpg.io/"):
		case kind == "PersistentVolumeClaim":
		case kind == "Kustomization" && strings.HasPrefix(o.API, "kustomize.toolkit.fluxcd.io/"):
			// It applies the project's own package, and takes it along when it goes.
		case kind == "ObjectStore" && strings.HasPrefix(o.API, "barmancloud.cnpg.io/"):
			r.backups[project] = append(r.backups[project], o.Spec.Configuration.DestinationPath)
			continue
		case kind == "CiliumNetworkPolicy" && o.Metadata.Name == offlinePolicy:
			r.offline[project] = true
			continue
		default:
			continue
		}
		if data, ok := r.objects[project]; ok {
			data[kind]++
		}
	}
	return r, nil
}

const offlinePolicy = "hosting-ended"

// guard refuses a change that would delete a hosted project's data before the customer's days
// are over. The entry must already be in the base, so ending and removing are two changes.
func guard(base, head revision, now time.Time) error {
	var problems []string
	for project := range head.domains {
		_, hosted := head.objects[project]
		_, ended := endingOf(head.ended, project)
		if !hosted || ended {
			problems = append(problems, fmt.Sprintf("%s: remove the hosted domain and its approval when hosting ends", project))
		}
	}
	for project, before := range base.objects {
		after := head.objects[project]
		for kind, count := range before {
			if count == 0 || after[kind] > 0 {
				continue // one that is replaced by another is a migration
			}
			entry, ok := endingOf(base.ended, project)
			if !ok {
				problems = append(problems, fmt.Sprintf("%s: this removes its %s, but %s on main has no entry for it. End the hosting first, in a change of its own", project, kind, recordPath))
			} else if err := entry.mayGo(now); err != nil {
				problems = append(problems, fmt.Sprintf("%s: this removes its %s, but %v", project, kind, err))
			}
		}
	}
	for _, entry := range head.ended {
		if _, here := head.objects[entry.Project]; here && !head.offline[entry.Project] {
			problems = append(problems, fmt.Sprintf("%s: its hosting has ended, but the policy %s that takes it offline is missing", entry.Project, offlinePolicy))
		}
		if old, _ := endingOf(base.ended, entry.Project); reflect.DeepEqual(old, entry) {
			continue
		}
		_, hosted := base.objects[strings.TrimSuffix(entry.Project, "-dev")]
		if _, itself := base.objects[entry.Project]; !hosted && !itself {
			problems = append(problems, fmt.Sprintf("%s: no such project is in the manifests on main. Check the name", entry.Project))
		}
		recorded, declared := slices.Sorted(slices.Values(entry.Backups)), slices.Sorted(slices.Values(base.backups[entry.Project]))
		if !slices.Equal(recorded, declared) {
			problems = append(problems, fmt.Sprintf("%s: the entry names the backups %q, but the manifests name %q", entry.Project, recorded, declared))
		}
		last, _ := date(entry.LastDay)
		if !now.After(last.AddDate(0, 0, 1)) {
			problems = append(problems, fmt.Sprintf("%s: %s, its last day, is not over yet", entry.Project, entry.LastDay))
		}
		if now.After(last.AddDate(0, 0, oldestLastDay+1)) {
			problems = append(problems, fmt.Sprintf("%s: its last day %s is more than %d days ago. Check the year", entry.Project, entry.LastDay, oldestLastDay))
		}
		if requested, err := date(entry.DeletionRequested); err == nil && (requested.Before(last) || requested.After(now)) {
			problems = append(problems, fmt.Sprintf("%s: the deletion cannot have been requested on %s", entry.Project, entry.DeletionRequested))
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return errors.New(strings.Join(problems, "\n"))
	}
	return nil
}

// guardFiles runs guard on the files that scripts/guard-hosted-project-removal.sh prepares.
func guardFiles(paths []string, now time.Time) error {
	var contents [4][]byte
	for i, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		contents[i] = data
	}
	base, err := readRevision(contents[0], contents[1])
	if err != nil {
		return fmt.Errorf("base: %w", err)
	}
	head, err := readRevision(contents[2], contents[3])
	if err != nil {
		return fmt.Errorf("head: %w", err)
	}
	if err := guard(base, head, now); err != nil {
		return err
	}
	fmt.Printf("No hosted project's data goes too early (%d projects checked).\n", len(base.objects))
	return nil
}
