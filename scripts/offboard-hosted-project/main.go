// Command offboard-hosted-project deletes what a removed hosted project leaves on the
// platform, and shows that its backups expire in time (#7926). It is the tool behind
// docs/operations/offboard-hosted-project.md.
//
//	list <project>                                  shows what would go, and a code for that list
//	delete <project> <code>                         deletes exactly the list with that code
//	check <project> <deleted>                                       shows what is left, and when the backups are gone
//
//	guard <base> <its record> <head> <its record>   refuses a removal from Git that comes too early
//
// Dates are YYYY-MM-DD, in Danish time. Nothing is ever deleted before the customer's days are
// over (ended.yaml), or without the project's name and the code of a list that was shown first. If anything changed since, the code no longer fits
// and nothing is deleted. No state is kept: every run reads what is there, so a run that
// stopped halfway shows up in the next list and in check.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	longhornSystem  = "longhorn-system"
	reclaimPolicy   = "persistentVolumeReclaimPolicy"
	operationWindow = 20 * time.Minute
	day             = 24 * time.Hour
	// The data processing agreement, section 9: the customer can ask for a copy for 30 days
	// after the end, and backup copies are gone at most 30 days after the deletion.
	exportDays = 30
	backupDays = 30
	// The bucket deletes an object within a day of the age its rule names.
	expiryAge = 29 * 24 * 60 * 60
)

var (
	namespaces  = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	secrets     = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	claims      = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	volumes     = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}
	attachments = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "volumeattachments"}
	roles       = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
	stores      = schema.GroupVersionResource{Group: "barmancloud.cnpg.io", Version: "v1", Resource: "objectstores"}
	bindings    = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}
	databases   = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	longhorn    = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
	tenants     = schema.GroupVersionResource{Group: "kro.run", Version: "v1alpha1", Resource: "tenants"}
	lifecycles  = schema.GroupVersionResource{Group: "cloudflare.m.crossplane.io", Version: "v1alpha1", Resource: "r2bucketlifecycles"}
	backups     = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backups"}
	archives    = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backuprepositories"}
	workloads   = []schema.GroupVersionResource{
		{Group: "apps", Version: "v1", Resource: "deployments"},
		{Group: "apps", Version: "v1", Resource: "statefulsets"},
		secrets,
		{Version: "v1", Resource: "configmaps"},
	}

	projectName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,50}[a-z0-9]$`)
	codeShape   = regexp.MustCompile(`^[a-f0-9]{16}$`)
	word        = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9-]*`)
)

func main() {
	log.SetFlags(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, operationWindow)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		log.Fatal("NOT DONE: ", err)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 5 && args[0] == "guard" {
		return guardFiles(args[1:], time.Now())
	}
	if os.Getenv("KUBECONFIG") == "" {
		return errors.New("run through the protected offboard-hosted-project workflow")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: os.Getenv("KUBECONFIG")},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}
	kube, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	return offboarding{kube: kube, root: ".", out: os.Stdout, now: func() time.Time { return time.Now().In(denmark()) }, poll: 2 * time.Second}.run(ctx, args)
}

type offboarding struct {
	kube dynamic.Interface
	root string // the repository as it is on main
	out  io.Writer
	now  func() time.Time
	poll time.Duration
}

// say writes to the captured output. A failed write changes nothing about the work.
func (o offboarding) say(format string, values ...any) {
	_, _ = fmt.Fprintf(o.out, format, values...)
}

// item is one object that must go. The code covers every item, UID included.
type item struct {
	resource             schema.GroupVersionResource
	namespace, name, uid string
	note                 string
}

func (i item) String() string {
	name := i.name
	if i.namespace != "" {
		name = i.namespace + "/" + name
	}
	return i.resource.GroupResource().String() + " " + name + " " + i.uid
}

func code(project string, items []item) string {
	lines := []string{project}
	for _, i := range items {
		lines = append(lines, i.String())
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:8])
}

func (o offboarding) run(ctx context.Context, args []string) error {
	usage := errors.New("want: list <project> | delete <project> <code> | check <project> <deletion date>")
	if len(args) < 2 {
		return usage
	}
	command, project, rest := args[0], args[1], args[2:]
	if !projectName.MatchString(project) || strings.Contains(project, "--") {
		return errors.New("that is not the name of a project")
	}
	switch {
	case command == "list" && len(rest) == 0:
		return o.list(ctx, project)
	case command == "delete" && len(rest) == 1 && codeShape.MatchString(rest[0]):
		return o.delete(ctx, project, rest[0])
	case command == "check" && len(rest) == 1:
		deleted, err := date(rest[0])
		if err != nil {
			return usage
		}
		return o.check(ctx, project, deleted)
	}
	return usage
}

func (o offboarding) list(ctx context.Context, project string) error {
	entry, err := o.ending(project)
	if err != nil {
		return err
	}
	if err := o.removed(ctx, project); err != nil {
		return err
	}
	items, err := o.items(ctx, project)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		o.say("Nothing of %s is left to delete.\n", project)
		return nil
	}
	o.say("This goes, and nothing else:\n")
	o.print(items)
	if err := o.contents(ctx, project); err != nil {
		return err
	}
	o.say("\nNothing was changed. To delete exactly this list, give delete the code %s\n", code(project, items))
	return o.expire(ctx, entry, o.now())
}

func (o offboarding) delete(ctx context.Context, project, shown string) error {
	entry, err := o.ending(project)
	if err != nil {
		return err
	}
	if err := entry.mayGo(o.now()); err != nil {
		return err
	}
	if late := int(o.now().Sub(entry.firstDay()) / day); late > 0 {
		o.say("Late: the agreement says 30 days after the end, and that was %d days ago.\n", late)
	}
	if err := o.removed(ctx, project); err != nil {
		return err
	}
	items, err := o.items(ctx, project)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		o.say("Nothing of %s is left to delete. Nothing was changed.\n", project)
		return nil
	}
	if code(project, items) != shown {
		o.print(items)
		return errors.New("this is not the list that was shown; nothing was changed. Run list again and read it")
	}
	if err := o.expire(ctx, entry, o.now()); err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	o.say("Deleting:\n")
	o.print(items)
	if err := o.remove(ctx, project, items); err != nil {
		return fmt.Errorf("stopped before everything was gone, run list again: %w", err)
	}
	left, err := o.items(ctx, project)
	if err != nil {
		return fmt.Errorf("deleted, but not verified, run check: %w", err)
	}
	if len(left) > 0 {
		o.print(left)
		return errors.New("something of the project appeared during the deletion, run list again")
	}
	o.say("\nEverything on the list is gone. Deletion date: %s\n", o.now().Format(time.DateOnly))
	return nil
}

// ending reads the project's entry from the record on main.
func (o offboarding) ending(project string) (ending, error) {
	data, err := os.ReadFile(filepath.Join(o.root, recordPath))
	if err != nil {
		return ending{}, errors.New("the record of ended projects cannot be read")
	}
	projects, err := parseEnded(data)
	if err != nil {
		return ending{}, err
	}
	entry, ok := endingOf(projects, project)
	if !ok {
		return ending{}, fmt.Errorf("%s has no entry for %s, so its hosting has not ended", recordPath, project)
	}
	return entry, nil
}

func (o offboarding) check(ctx context.Context, project string, deleted time.Time) error {
	entry, err := o.ending(project)
	if err != nil {
		return err
	}
	if deleted.After(o.now()) {
		return errors.New("the deletion date is in the future")
	}
	if err := o.removed(ctx, project); err != nil {
		return err
	}
	items, err := o.items(ctx, project)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		o.print(items)
		return errors.New("the project is not gone from the platform")
	}
	o.say("Nothing of %s is left in the cluster.\n", project)
	o.say("The deletion date %s must be the one that delete printed.\n", deleted.Format(time.DateOnly))
	if err := o.expire(ctx, entry, deleted.AddDate(0, 0, 1).Add(-time.Second)); err != nil {
		return err
	}
	o.say(`
Not visible from here, so check by hand (docs/operations/offboard-hosted-project.md):
  - secrets under apps/%[1]s/ in OpenBao, and the policy app-%[1]s-readonly there
  - DNS records of the project
  - volumes in the Hetzner project that no PersistentVolume names
  - the backup key in Cloudflare, revoked
  - after the last date above: every place above and the folder kopia/%[1]s/ are empty
`, project)
	return nil
}

func (o offboarding) print(items []item) {
	for _, i := range items {
		o.say("  - %s%s\n", i, i.note)
	}
}

// contents names what goes along with the namespace: names only, never a value. It is not part of the code: running
// software changes these all the time.
func (o offboarding) contents(ctx context.Context, project string) error {
	o.say("Inside the namespace, and gone with it:\n")
	found := false
	for _, resource := range append([]schema.GroupVersionResource{claims}, workloads...) {
		objects, err := o.kube.Resource(resource).Namespace(project).List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("list %s: %w", resource.Resource, err)
		}
		for _, object := range objects.Items {
			found = true
			o.say("  - %s %s\n", resource.Resource, object.GetName())
		}
	}
	if !found {
		o.say("  - nothing\n")
	}
	return nil
}

// removed refuses a project that Git or kro still declares: it would come back, and every
// part of the platform itself is declared in Git, so none of it can be named here.
func (o offboarding) removed(ctx context.Context, project string) error {
	if strings.HasPrefix(project, "kube-") || project == "default" {
		return errors.New("that namespace is part of the platform")
	}
	names := []string{project + "-db", project + "-db-backups", project + "-db-backup-r2", project + "-db-daily"}
	for _, prefix := range []string{"", "app-", "policy-", "policy-app-", "auth-backend-role-", "auth-backend-role-app-"} {
		for _, suffix := range []string{"", "-readonly", "-preview", "-preview-readonly", "-smtp-seed", "-smtp-readonly"} {
			names = append(names, prefix+project+suffix)
		}
	}
	// A longer name may be another project's (case and case-2), so it is shown, not refused.
	similar := regexp.MustCompile(`(^|-)` + regexp.QuoteMeta(project) + `(-|$)`)
	if _, err := os.Stat(filepath.Join(o.root, "k8s/bases/apps/tenants/kustomization.yaml")); err != nil {
		return errors.New("the manifests on main cannot be read")
	}
	var found, alike []string
	read := func(path string) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for number, line := range strings.Split(string(data), "\n") {
			words := word.FindAllString(line, -1)
			exact := slices.ContainsFunc(words, func(w string) bool { return slices.Contains(names, w) })
			if !exact && !slices.ContainsFunc(words, similar.MatchString) {
				continue
			}
			relative, err := filepath.Rel(o.root, path)
			if err != nil {
				return err
			}
			if where := fmt.Sprintf("%s:%d", relative, number+1); exact {
				found = append(found, where)
			} else {
				alike = append(alike, where)
			}
		}
		return nil
	}
	if err := filepath.WalkDir(filepath.Join(o.root, "k8s"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == project && filepath.Base(filepath.Dir(path)) == "tenants" {
				found = append(found, path)
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		return read(path)
	}); err != nil {
		return err
	}
	if err := read(filepath.Join(o.root, "scripts/migrate-longhorn-v2/host_reboot.go")); err != nil {
		return err
	}
	if len(found) > 0 {
		return fmt.Errorf("the manifests in Git still name the project, so remove it there first:\n  %s", strings.Join(found, "\n  "))
	}
	if len(alike) > 0 {
		o.say("Git has names that look like the project's. Check that they are not:\n  %s\n", strings.Join(alike, "\n  "))
	}
	declared, err := o.kube.Resource(tenants).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list tenants: %w", err)
	}
	for _, tenant := range declared.Items {
		if text(&tenant, "spec", "name") == project || tenant.GetName() == project {
			return fmt.Errorf("the Tenant %s still exists, so its removal from Git is not deployed", tenant.GetName())
		}
	}
	return o.domainRemoved(ctx, project)
}

// items returns everything of the project that is left in the cluster, in the order it goes.
func (o offboarding) items(ctx context.Context, project string) ([]item, error) {
	var items []item
	add := func(resource schema.GroupVersionResource, object *unstructured.Unstructured, note string) {
		items = append(items, item{resource, object.GetNamespace(), object.GetName(), string(object.GetUID()), note})
	}
	namespace, err := o.kube.Resource(namespaces).Get(ctx, project, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("read the namespace: %w", err)
	}
	if err == nil {
		// Every project's namespace carries one of these. The platform's own do not, or are in Git.
		if by := namespace.GetLabels()["app.kubernetes.io/managed-by"]; by != "kro" && by != "ksail" {
			return nil, errors.New("the namespace does not belong to a hosted project")
		}
		if namespace.GetLabels()["platform.devantler.tech/hosted-domain"] != "" {
			return nil, errors.New("the hosted domain approval still exists on the namespace")
		}
		clusters, err := o.kube.Resource(databases).Namespace(project).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list databases: %w", err)
		}
		for i := range clusters.Items {
			add(databases, &clusters.Items[i], "")
		}
		add(namespaces, namespace, ", with everything in it")
	}
	if _, err := o.kube.Resource(namespaces).Get(ctx, project+"-dev", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		if err != nil {
			return nil, fmt.Errorf("read the preview namespace: %w", err)
		}
		return nil, previewLeft(project, "namespace "+project+"-dev")
	}
	for _, resource := range []schema.GroupVersionResource{bindings, roles} {
		granted, err := o.kube.Resource(resource).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", resource.Resource, err)
		}
		for i := range granted.Items {
			binding := &granted.Items[i]
			if binding.GetNamespace() == project {
				continue // goes with the namespace
			}
			subjects, _, _ := unstructured.NestedSlice(binding.Object, "subjects")
			if slices.ContainsFunc(subjects, subjectOf(project+"-dev")) {
				return nil, previewLeft(project, resource.Resource+" "+binding.GetName())
			}
			if !slices.ContainsFunc(subjects, subjectOf(project)) {
				continue
			}
			if len(subjects) > 1 {
				return nil, fmt.Errorf("%s %s names the project beside others: remove it there by hand", resource.Resource, binding.GetName())
			}
			add(resource, binding, "")
		}
	}
	all, err := o.kube.Resource(volumes).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	present, owners := map[string]string{}, map[string]string{}
	for i := range all.Items {
		pv := &all.Items[i]
		if handle := text(pv, "spec", "csi", "volumeHandle"); handle != "" {
			if other, twice := present[handle]; twice && slices.Contains([]string{owners[other], text(pv, "spec", "claimRef", "namespace")}, project) {
				return nil, fmt.Errorf("the volumes %s and %s share one storage, so neither can be deleted safely", other, pv.GetName())
			}
			present[handle] = pv.GetName()
			owners[pv.GetName()] = text(pv, "spec", "claimRef", "namespace")
		}
		switch text(pv, "spec", "claimRef", "namespace") {
		case project + "-dev":
			return nil, previewLeft(project, "volume "+pv.GetName())
		case project:
			add(volumes, pv, ", with its storage, from the claim "+text(pv, "spec", "claimRef", "name"))
		}
	}
	storage, err := o.kube.Resource(longhorn).Namespace(longhornSystem).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list Longhorn volumes: %w", err)
	}
	for i := range storage.Items {
		v := &storage.Items[i]
		if present[v.GetName()] != "" {
			continue
		}
		// Storage whose PersistentVolume is gone: nothing else would ever name it again.
		switch text(v, "status", "kubernetesStatus", "namespace") {
		case project + "-dev":
			return nil, previewLeft(project, "storage "+v.GetName())
		case project:
			add(longhorn, v, ", storage without a volume")
		}
	}
	certificate, err := o.domainCertificate(ctx, project)
	if err != nil {
		return nil, err
	}
	if certificate != nil {
		add(secrets, certificate, ", the certificate of its domain")
	}
	return items, nil
}

// previewLeft stops the work: a preview has its own namespace and is offboarded like a project.
func previewLeft(project, what string) error {
	return fmt.Errorf("the preview %s-dev is still there (%s): offboard it first, under its own name", project, what)
}

// subjectOf matches a service account of the namespace, and the group of all of them.
func subjectOf(namespace string) func(any) bool {
	return func(subject any) bool {
		fields, _ := subject.(map[string]any)
		return fields["namespace"] == namespace || fields["name"] == "system:serviceaccounts:"+namespace ||
			strings.HasPrefix(fmt.Sprint(fields["name"]), "system:serviceaccount:"+namespace+":")
	}
}

// remove deletes the items in order. Each deletion names the UID that was shown, so a new
// object under the same name stays.
func (o offboarding) remove(ctx context.Context, project string, items []item) error {
	for _, i := range items {
		var err error
		if i.resource == volumes {
			err = o.discard(ctx, project, i)
		} else {
			err = o.deleteExact(ctx, i)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", i, err)
		}
	}
	return nil
}

func (o offboarding) deleteExact(ctx context.Context, i item) error {
	uid := types.UID(i.uid)
	if i.resource == longhorn {
		if err := wait.PollUntilContextCancel(ctx, o.poll, true, func(ctx context.Context) (bool, error) {
			storage, err := o.kube.Resource(i.resource).Namespace(i.namespace).Get(ctx, i.name, metav1.GetOptions{})
			if err != nil {
				return apierrors.IsNotFound(err), ignoreGone(err)
			}
			return text(storage, "status", "state") == "detached", nil
		}); err != nil {
			return fmt.Errorf("the storage is still in use: %w", err)
		}
	}
	err := o.kube.Resource(i.resource).Namespace(i.namespace).Delete(ctx, i.name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	if err != nil {
		return ignoreGone(err)
	}
	return o.gone(ctx, i.resource, i.namespace, i.name)
}

// discard follows "To discard the data" in docs/adr/storage-retention.md: with the reclaim
// policy Delete, the provisioner removes the storage and then the PersistentVolume.
func (o offboarding) discard(ctx context.Context, project string, i item) error {
	var pv *unstructured.Unstructured
	// After the claim is gone, the volume is released and detached a moment later.
	if err := wait.PollUntilContextCancel(ctx, o.poll, true, func(ctx context.Context) (bool, error) {
		var err error
		pv, err = o.kube.Resource(volumes).Get(ctx, i.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			pv = nil
			return true, nil
		}
		if err != nil || text(pv, "status", "phase") == "Bound" {
			return false, err
		}
		attached, err := o.kube.Resource(attachments).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Errorf("list volume attachments: %w", err)
		}
		return !slices.ContainsFunc(attached.Items, func(a unstructured.Unstructured) bool {
			return text(&a, "spec", "source", "persistentVolumeName") == i.name
		}), nil
	}); err != nil {
		return fmt.Errorf("the volume is still in use: %w", err)
	}
	if pv != nil {
		if string(pv.GetUID()) != i.uid || text(pv, "spec", "claimRef", "namespace") != project {
			return errors.New("this is no longer the volume that was shown")
		}
		if phase := text(pv, "status", "phase"); phase != "Released" && phase != "Failed" {
			return fmt.Errorf("unexpected phase %q", phase)
		}
		if policy := text(pv, "spec", reclaimPolicy); policy != "Delete" {
			patch, err := json.Marshal([]map[string]any{
				{"op": "test", "path": "/metadata/uid", "value": i.uid},
				{"op": "test", "path": "/metadata/resourceVersion", "value": pv.GetResourceVersion()},
				{"op": "test", "path": "/spec/claimRef/namespace", "value": project},
				{"op": "replace", "path": "/spec/" + reclaimPolicy, "value": "Delete"},
			})
			if err != nil {
				return err
			}
			if _, err := o.kube.Resource(volumes).Patch(ctx, i.name, types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
				return fmt.Errorf("set the reclaim policy: %w", err)
			}
		}
	}
	if err := o.gone(ctx, volumes, "", i.name); err != nil {
		return err
	}
	if pv != nil && text(pv, "spec", "csi", "driver") == "driver.longhorn.io" {
		return o.gone(ctx, longhorn, longhornSystem, text(pv, "spec", "csi", "volumeHandle"))
	}
	return nil
}

func (o offboarding) gone(ctx context.Context, resource schema.GroupVersionResource, namespace, name string) error {
	return wait.PollUntilContextCancel(ctx, o.poll, true, func(ctx context.Context) (bool, error) {
		_, err := o.kube.Resource(resource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), ignoreGone(err)
	})
}

// expire shows when the last backup copy is gone if the platform data goes at the given
// time. It fails if a copy would outlive the agreement's 30 days or never expire.
func (o offboarding) expire(ctx context.Context, entry ending, deleted time.Time) error {
	project := entry.Project
	limit := deleted.AddDate(0, 0, backupDays)
	last := deleted
	if err := o.stored(ctx, entry); err != nil {
		return err
	}
	rules, err := o.kube.Resource(lifecycles).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the rules of the backup buckets: %w", err)
	}
	own := entry.Project + "-db-backups"
	if slices.ContainsFunc(rules.Items, func(rule unstructured.Unstructured) bool {
		return text(&rule, "spec", "forProvider", "bucketName") == own
	}) &&
		!slices.ContainsFunc(entry.Backups, func(path string) bool { return strings.HasPrefix(path, "s3://"+own+"/") }) {
		return fmt.Errorf("the project has the bucket %s, which the record does not say", own)
	}
	o.say("\nBackups:\n")
	if len(entry.Backups) == 0 {
		o.say("  - the record says that the project had no database backups\n")
	}
	for _, path := range entry.Backups {
		if !slices.ContainsFunc(rules.Items, func(rule unstructured.Unstructured) bool { return expires(&rule, path) }) {
			return fmt.Errorf("no active rule deletes %s after 29 days, so its backups would stay", path)
		}
		last = limit
		o.say("  - %s is empty by %s\n", path, last.Format(time.DateOnly))
	}
	copies, err := o.kube.Resource(backups).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Velero backups: %w", err)
	}
	for i := range copies.Items {
		b := &copies.Items[i]

		if !covers(b, project) {
			continue
		}
		// Velero makes the record again when it reads a backup back from the bucket, so the
		// record's own age says nothing. A backup without a start time counts.
		if started, err := time.Parse(time.RFC3339, text(b, "status", "startTimestamp")); err == nil && started.After(deleted) {
			o.say("  - the Velero backup %s was made on %s, after the deletion date, so it is taken not to hold the project\n", b.GetName(), started.In(denmark()).Format(time.DateOnly))
			continue
		}
		expiry, err := time.Parse(time.RFC3339, text(b, "status", "expiration"))
		if err != nil {
			return fmt.Errorf("the Velero backup %s has no expiry", b.GetName())
		}
		if o.now().After(expiry.Add(day)) {
			return fmt.Errorf("the Velero backup %s expired on %s but is still there", b.GetName(), expiry.In(denmark()).Format(time.DateOnly))
		}
		if expiry.After(limit) {
			return fmt.Errorf("the Velero backup %s expires on %s, more than %d days after the deletion", b.GetName(), expiry.In(denmark()).Format(time.DateOnly), backupDays)
		}
		if expiry.After(last) {
			last = expiry
		}
		o.say("  - the Velero backup %s expires on %s\n", b.GetName(), expiry.In(denmark()).Format(time.DateOnly))
	}
	repositories, err := o.kube.Resource(archives).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Velero repositories: %w", err)
	}
	for i := range repositories.Items {
		if r := &repositories.Items[i]; text(r, "spec", "volumeNamespace") == project {
			o.say("  - the Velero repository %s was last cleaned at %s; it holds the volumes until a cleaning after the last backup expired\n",
				r.GetName(), text(r, "status", "lastMaintenanceTime"))
		}
	}
	o.say("Last backup copy gone: %s at the latest. The agreement allows until %s.\n", last.Format(time.DateOnly), limit.Format(time.DateOnly))
	return nil
}

// stored refuses a project whose database, while it is still here, has backups that the
// record does not know.
func (o offboarding) stored(ctx context.Context, entry ending) error {
	found, err := o.kube.Resource(stores).Namespace(entry.Project).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list object stores: %w", err)
	}
	clusters, err := o.kube.Resource(databases).Namespace(entry.Project).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list databases: %w", err)
	}
	var paths []string
	for i := range found.Items {
		paths = append(paths, text(&found.Items[i], "spec", "configuration", "destinationPath"))
	}
	for i := range clusters.Items {
		cluster := &clusters.Items[i]
		if path := text(cluster, "spec", "backup", "barmanObjectStore", "destinationPath"); path != "" {
			paths = append(paths, path)
		}
		// Its store may be gone already. Then only the record tells where the backups are.
		plugins, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "plugins")
		if len(plugins) > 0 && len(entry.Backups) == 0 {
			return fmt.Errorf("the database %s has backups, but the record says there are none", cluster.GetName())
		}
	}
	for _, path := range paths {
		if !slices.Contains(entry.Backups, path) {
			return fmt.Errorf("the project is also backed up to %q, which the record does not say", path)
		}
	}
	return nil
}

// expires says whether an active rule deletes every object under the path at 29 days or less.
func expires(lifecycle *unstructured.Unstructured, path string) bool {
	bucket, folder, _ := strings.Cut(strings.TrimPrefix(path, "s3://"), "/")
	if text(lifecycle, "spec", "forProvider", "bucketName") != bucket {
		return false
	}
	conditions, _, _ := unstructured.NestedSlice(lifecycle.Object, "status", "conditions")
	if !slices.ContainsFunc(conditions, func(c any) bool {
		fields, _ := c.(map[string]any)
		return fields["type"] == "Synced" && fields["status"] == "True"
	}) {
		return false
	}
	active, _, _ := unstructured.NestedStringSlice(lifecycle.Object, "status", "atProvider", "ruleIds")
	rules, _, _ := unstructured.NestedSlice(lifecycle.Object, "spec", "forProvider", "rules")
	return slices.ContainsFunc(rules, func(r any) bool {
		rule, _ := r.(map[string]any)
		id, _ := rule["id"].(string)
		prefix, _, _ := unstructured.NestedString(rule, "conditions", "prefix")
		kind, _, _ := unstructured.NestedString(rule, "deleteObjectsTransition", "condition", "type")
		age, found, _ := unstructured.NestedInt64(rule, "deleteObjectsTransition", "condition", "maxAge")
		return rule["enabled"] == true && slices.Contains(active, id) && strings.HasPrefix(folder+"/", prefix) && kind == "Age" && found && age <= expiryAge
	})
}

// covers says whether a Velero backup can hold the project. Unknown patterns count as yes.
func covers(backup *unstructured.Unstructured, project string) bool {
	excluded, _, _ := unstructured.NestedStringSlice(backup.Object, "spec", "excludedNamespaces")
	included, _, _ := unstructured.NestedStringSlice(backup.Object, "spec", "includedNamespaces")
	if slices.Contains(excluded, project) {
		return false
	}
	return len(included) == 0 || slices.ContainsFunc(included, func(n string) bool { return n == project || strings.Contains(n, "*") })
}

func ignoreGone(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func text(object *unstructured.Unstructured, path ...string) string {
	value, _, err := unstructured.NestedString(object.Object, path...)
	if err != nil {
		return ""
	}
	return value
}
