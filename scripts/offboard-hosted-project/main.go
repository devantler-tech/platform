// Command offboard-hosted-project deletes what a removed hosted project leaves on the
// platform, and shows that its backups expire in time (#7926). It is the tool behind
// docs/operations/offboard-hosted-project.md.
//
//	list <project>                                  shows what would go, and a code for that list
//	delete <project> <end> <code> [on-request]      deletes exactly the list with that code
//	check <project> <deleted> [no-database]                       shows what is left, and when the backups are gone
//
// Dates are YYYY-MM-DD, in UTC. Nothing is ever deleted without the project's name and the
// code of a list that was shown first. If anything changed since, the code no longer fits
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
	claims      = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	volumes     = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}
	attachments = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "volumeattachments"}
	roles       = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
	stores      = schema.GroupVersionResource{Group: "barmancloud.cnpg.io", Version: "v1", Resource: "objectstores"}
	bindings    = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}
	databases   = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	longhorn    = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
	tenants     = schema.GroupVersionResource{Group: "kro.run", Version: "v1alpha1", Resource: "tenants"}
	buckets     = schema.GroupVersionResource{Group: "cloudflare.m.crossplane.io", Version: "v1alpha1", Resource: "r2buckets"}
	lifecycles  = schema.GroupVersionResource{Group: "cloudflare.m.crossplane.io", Version: "v1alpha1", Resource: "r2bucketlifecycles"}
	backups     = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backups"}
	archives    = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backuprepositories"}
	workloads   = []schema.GroupVersionResource{
		{Group: "apps", Version: "v1", Resource: "deployments"},
		{Group: "apps", Version: "v1", Resource: "statefulsets"},
		{Version: "v1", Resource: "secrets"},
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
	return offboarding{kube: kube, root: ".", out: os.Stdout, now: func() time.Time { return time.Now().UTC() }, poll: 2 * time.Second}.run(ctx, args)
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
	usage := errors.New("want: list <project> | delete <project> <end date> <code> [on-request] | check <project> <deletion date> [no-database]")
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
	case command == "delete" && (len(rest) == 2 || len(rest) == 3 && rest[2] == "on-request") && codeShape.MatchString(rest[1]):
		end, err := time.Parse(time.DateOnly, rest[0])
		if err != nil {
			return usage
		}
		return o.delete(ctx, project, end, rest[1], len(rest) == 3)
	case command == "check" && (len(rest) == 1 || len(rest) == 2 && rest[1] == "no-database"):
		deleted, err := time.Parse(time.DateOnly, rest[0])
		if err != nil {
			return usage
		}
		return o.check(ctx, project, deleted, len(rest) == 1)
	}
	return usage
}

func (o offboarding) list(ctx context.Context, project string) error {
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
	return o.expire(ctx, project, o.now(), hasDatabase(project, items))
}

func (o offboarding) delete(ctx context.Context, project string, end time.Time, shown string, onRequest bool) error {
	if end.After(o.now()) {
		return errors.New("the hosting has not ended yet")
	}
	// The end date is the last day of hosting, so 30 days after the end is the start of day 31.
	last := end.Add(exportDays * day)
	if first := last.Add(day); o.now().Before(first) && !onRequest {
		return fmt.Errorf("the customer can ask for a copy until %s; add on-request only if the customer asked for an earlier deletion", last.Format(time.DateOnly))
	} else if late := int(o.now().Sub(first) / day); late > 0 {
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
	if err := o.expire(ctx, project, o.now(), hasDatabase(project, items)); err != nil {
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

func (o offboarding) check(ctx context.Context, project string, deleted time.Time, hasDatabase bool) error {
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
	if err := o.expire(ctx, project, deleted.Add(day-time.Second), hasDatabase); err != nil {
		return err
	}
	o.say(`
Not visible from here, so check by hand (docs/operations/offboard-hosted-project.md):
  - secrets under apps/%[1]s/ in OpenBao, and the policy app-%[1]s-readonly there
  - DNS records of the project
  - volumes in the Hetzner project that no PersistentVolume names
  - the backup key in Cloudflare, revoked
  - after the last date above: the bucket %[1]s-db-backups and the folder kopia/%[1]s/ are empty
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
	return nil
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
	present := map[string]bool{}
	for i := range all.Items {
		pv := &all.Items[i]
		present[text(pv, "spec", "csi", "volumeHandle")] = true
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
		if present[v.GetName()] {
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

// hasDatabase says whether the project had a database. Once its namespace is gone, only the
// volumes still tell.
func hasDatabase(project string, items []item) bool {
	return slices.ContainsFunc(items, func(i item) bool {
		return i.resource == databases || strings.Contains(i.note, " from the claim "+project+"-db-")
	})
}

// expire shows when the last backup copy is gone if the platform data goes at the given
// time. It fails if a copy would outlive the agreement's 30 days or never expire.
func (o offboarding) expire(ctx context.Context, project string, deleted time.Time, hasDatabase bool) error {
	limit := deleted.Add(backupDays * day)
	last := deleted
	bucket := project + "-db-backups"
	declared, err := o.named(ctx, buckets, "name", bucket)
	if err != nil {
		return err
	}
	rules, err := o.named(ctx, lifecycles, "bucketName", bucket)
	if err != nil {
		return err
	}
	o.say("\nBackups:\n")
	switch {
	case len(declared) == 0 && len(rules) == 0 && !hasDatabase:
		o.say("  - no bucket %s and no sign of a database here; step 0 of the runbook says whether there was one\n", bucket)
	case len(declared) != 1 || len(rules) != 1 || !expires(&rules[0]):
		return fmt.Errorf("no active rule deletes everything in the bucket %s after 29 days, so its backups would stay. If the project had no database, or its bucket was already emptied and removed, use check with no-database", bucket)
	default:
		last = deleted.Add(backupDays * day)
		o.say("  - the bucket %s is empty by %s\n", bucket, last.Format(time.DateOnly))
	}
	if err := o.stored(ctx, project, bucket); err != nil {
		return err
	}
	copies, err := o.kube.Resource(backups).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Velero backups: %w", err)
	}
	for i := range copies.Items {
		b := &copies.Items[i]
		started := b.GetCreationTimestamp().Time
		if !covers(b, project) {
			continue
		}
		if started.After(deleted) {
			o.say("  - the Velero backup %s was made on %s, after the deletion date, so it is taken not to hold the project\n", b.GetName(), started.Format(time.DateOnly))
			continue
		}
		expiry, err := time.Parse(time.RFC3339, text(b, "status", "expiration"))
		if err != nil {
			return fmt.Errorf("the Velero backup %s has no expiry", b.GetName())
		}
		if o.now().After(expiry.Add(day)) {
			return fmt.Errorf("the Velero backup %s expired on %s but is still there", b.GetName(), expiry.Format(time.DateOnly))
		}
		if expiry.After(limit) {
			return fmt.Errorf("the Velero backup %s expires on %s, more than %d days after the deletion", b.GetName(), expiry.Format(time.DateOnly), backupDays)
		}
		if expiry.After(last) {
			last = expiry
		}
		o.say("  - the Velero backup %s expires on %s\n", b.GetName(), expiry.Format(time.DateOnly))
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

// stored refuses a project whose database, while it is still here, is backed up anywhere but
// in the bucket whose rule was checked.
func (o offboarding) stored(ctx context.Context, project, bucket string) error {
	found, err := o.kube.Resource(stores).Namespace(project).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list object stores: %w", err)
	}
	clusters, err := o.kube.Resource(databases).Namespace(project).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list databases: %w", err)
	}
	var paths []string
	for i := range found.Items {
		paths = append(paths, text(&found.Items[i], "spec", "configuration", "destinationPath"))
	}
	for i := range clusters.Items {
		if path := text(&clusters.Items[i], "spec", "backup", "barmanObjectStore", "destinationPath"); path != "" {
			paths = append(paths, path)
		}
	}
	for _, path := range paths {
		if !strings.HasPrefix(path, "s3://"+bucket+"/") {
			return fmt.Errorf("the project is also backed up to %q, where nothing is known to delete it", path)
		}
	}
	return nil
}

func (o offboarding) named(ctx context.Context, resource schema.GroupVersionResource, field, bucket string) ([]unstructured.Unstructured, error) {
	objects, err := o.kube.Resource(resource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", resource.Resource, err)
	}
	return slices.DeleteFunc(objects.Items, func(object unstructured.Unstructured) bool {
		return text(&object, "spec", "forProvider", field) != bucket
	}), nil
}

// expires says whether an active rule deletes every object of the bucket at 29 days or less.
func expires(lifecycle *unstructured.Unstructured) bool {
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
		return rule["enabled"] == true && slices.Contains(active, id) && prefix == "" && kind == "Age" && found && age <= expiryAge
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
