package main

import (
	"strings"
	"testing"
	"time"
)

const (
	tenant    = "apiVersion: kro.run/v1alpha1\nkind: Tenant\nmetadata: {name: harbour, namespace: flux-system}\nspec: {name: harbour}\n---\n"
	preview   = "apiVersion: kro.run/v1alpha1\nkind: Tenant\nmetadata: {name: harbour-dev, namespace: flux-system}\nspec: {name: harbour}\n---\n"
	cluster   = "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata: {name: harbour-db, namespace: harbour}\n---\n"
	cluster2  = "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata: {name: harbour-db-v2, namespace: harbour}\n---\n"
	files     = "apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata: {name: uploads, namespace: harbour}\n---\n"
	namespace = "apiVersion: v1\nkind: Namespace\nmetadata: {name: orchard, labels: {app.kubernetes.io/managed-by: ksail}}\n---\n"
	unlabeled = "apiVersion: v1\nkind: Namespace\nmetadata: {name: orchard}\n---\n"
	pkg       = "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata: {name: orchard, namespace: orchard}\n---\n"
	offline   = "apiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata: {name: hosting-ended, namespace: harbour}\n---\n"
	other     = "apiVersion: v1\nkind: Namespace\nmetadata: {name: umami}\n---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: x, namespace: umami}\nspec: {name: [1]}\n"
	store     = "apiVersion: barmancloud.cnpg.io/v1\nkind: ObjectStore\nmetadata: {name: x, namespace: harbour}\nspec: {configuration: {destinationPath: \"s3://harbour-db-backups/harbour-db\"}}\n---\n"
	none      = "projects: []\n"
)

func record(project, lastDay, requested string) string {
	out := "projects:\n  - project: " + project + "\n    lastDay: \"" + lastDay + "\"\n"
	if requested != "" {
		out += "    deletionRequested: \"" + requested + "\"\n"
	}
	return out
}

func TestGuard(t *testing.T) {
	now := time.Date(2027, 3, 31, 9, 0, 0, 0, denmark())
	over, running := record("harbour", "2027-02-28", ""), record("harbour", "2027-03-01", "")
	all := tenant + cluster + files + namespace + pkg + other
	own := strings.ReplaceAll(namespace, "orchard", "harbour")
	for name, c := range map[string]struct{ base, baseRecord, head, headRecord, want string }{
		"nothing changes":                {all, none, all, none, ""},
		"tenant without an entry":        {all, none, cluster + files + namespace + pkg + other, none, "harbour: this removes its Tenant"},
		"entry and removal together":     {all, none, namespace + pkg + other, over, "no entry for it"},
		"removal while the days run":     {all, running, namespace + pkg + other, running, "until 2027-03-31"},
		"removal after the days":         {all, over, namespace + pkg + other, over, ""},
		"removal on request":             {all, record("harbour", "2027-03-01", "2027-03-10"), namespace + pkg + other, record("harbour", "2027-03-01", "2027-03-10"), ""},
		"request added with the removal": {all, running, namespace + pkg + other, record("harbour", "2027-03-01", "2027-03-10"), "until 2027-03-31"},
		"only the database":              {all, none, tenant + files + namespace + pkg + other, none, "harbour: this removes its Cluster"},
		"only the files":                 {all, none, tenant + cluster + namespace + pkg + other, none, "its PersistentVolumeClaim"},
		"database replaced by another":   {all, none, tenant + cluster2 + files + namespace + pkg + other, none, ""},
		"namespace":                      {all, none, tenant + cluster + files + pkg + other, none, "orchard: this removes its Namespace"},
		"label of the namespace":         {all, none, tenant + cluster + files + unlabeled + pkg + other, none, "orchard: this removes its Namespace"},
		"package of the project":         {all, none, tenant + cluster + files + namespace + other, none, "orchard: this removes its Kustomization"},
		"entry of another project":       {all, record("orchard", "2027-02-28", ""), namespace + pkg + other, none, "harbour: this removes"},
		"preview":                        {preview + all, none, all, none, ""},
		"only the preview is left":       {preview + all, over, preview + namespace + pkg + other, over, ""},
		"preview does not count":         {own + preview + all, none, own + preview + cluster + files + namespace + pkg + other, none, "harbour: this removes its Tenant"},
		"preview instead of the project": {all, none, preview + cluster + files + namespace + pkg + other, none, "harbour: this removes its Tenant"},
		"ended and offline":              {all, none, all + "---\n" + offline, record("harbour", "2027-03-30", ""), ""},
		"ended, not offline":             {all, none, all, record("harbour", "2027-03-30", ""), "that takes it offline is missing"},
		"last day is today":              {all, none, all + "---\n" + offline, record("harbour", "2027-03-31", ""), "is not over yet"},
		"wrong year":                     {all, none, all + "---\n" + offline, record("harbour", "2026-03-30", ""), "Check the year"},
		"old entry stays valid":          {all, record("harbour", "2026-03-30", ""), namespace + pkg + other, record("harbour", "2026-03-30", ""), ""},
		"old date written into an entry": {all, over, all + "---\n" + offline, record("harbour", "2026-02-28", ""), "Check the year"},
		"request before the last day":    {all, none, all + "---\n" + offline, record("harbour", "2027-03-30", "2027-03-29"), "cannot have been requested"},
		"request in the future":          {all, none, all + "---\n" + offline, record("harbour", "2027-03-30", "2027-04-02"), "cannot have been requested"},
		"backups in the entry":           {store + all, none, store + all + "---\n" + offline, record("harbour", "2027-03-30", "") + "    backups: [\"s3://harbour-db-backups/harbour-db\"]\n", ""},
		"backups left out":               {store + all, none, store + all + "---\n" + offline, record("harbour", "2027-03-30", ""), "but the manifests name"},
		"backups made up":                {all, none, all + "---\n" + offline, record("harbour", "2027-03-30", "") + "    backups: [\"s3://x/y\"]\n", "but the manifests name"},
		"no place for backups":           {all, none, all, over + "    backups: [\"somewhere\"]\n", "is not a place for backups"},
		"mistyped project":               {all, none, all, record("harbor", "2027-03-30", ""), "no such project"},
		"bucket not filled in":           {all, none, all, over + "    backups: [\"s3://${r2_bucket}/x\"]\n", "is not a place for backups"},
		"entry for a preview":            {all, none, all, record("harbour-dev", "2027-03-30", ""), ""},
		"unreadable record":              {all, none, all, "projects: [{project: harbour, lastday: x}]\n", "head: read the record"},
		"empty record":                   {all, none, all, "", "head: read the record"},
		"no date":                        {all, none, all, record("harbour", "soon", ""), "lastDay is not a date"},
		"the same project twice":         {all, none, all, over + "  - project: harbour\n    lastDay: \"2027-02-28\"\n", "repeated name"},
		"empty manifests":                {all, none, "", none, "manifests are empty"},
		"broken manifests":               {all, none, "a: [", none, "read the rendered manifests"},
	} {
		t.Run(name, func(t *testing.T) {
			paths := []string{}
			for i, content := range []string{c.base, c.baseRecord, c.head, c.headRecord} {
				path := t.TempDir() + "/" + string(rune('a'+i))
				write(t, path, content)
				paths = append(paths, path)
			}
			err := guardFiles(paths, now)
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}
