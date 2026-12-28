package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type assetPublicationFixture struct{ root, runner, bin string }

func publicationFixture(t *testing.T) assetPublicationFixture {
	t.Helper()
	f := assetPublicationFixture{root: t.TempDir()}
	f.runner, f.bin = filepath.Join(f.root, "runner"), filepath.Join(f.root, "bin")
	assetDir := filepath.Join(f.root, "scripts", "private-mail-config")
	for _, dir := range []string{f.runner, f.bin, assetDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, value string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"Dockerfile", "stage-webui.sh"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(assetDir, name), string(data), 0755)
	}
	library := filepath.Join("..", "tests", "lib", "pinned-download.shlib")
	data, err := os.ReadFile(library)
	if err != nil {
		t.Fatal(err)
	}
	fixtureLibrary := filepath.Join(f.root, "scripts", "tests", "lib", "pinned-download.shlib")
	if err := os.MkdirAll(filepath.Dir(fixtureLibrary), 0755); err != nil {
		t.Fatal(err)
	}
	write(fixtureLibrary, string(data), 0644)
	pins, err := json.Marshal(map[string]string{
		"version": "1.0.11", "url": "https://github.com/stalwartlabs/webui/releases/download/v1.0.11/webui.zip",
		"sha256":         "c8ab5014a65262af4c57ecf7602ffb31a6f6c67b5c6cb9f85f8a043e03e2f3bc",
		"license_sha256": "a7c6bf8df7d8fb707af606599f275e0eb192cd28492c95593b0608ca966c8df1",
	})
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(assetDir, "webui-pins.json"), string(pins), 0644)
	write(filepath.Join(assetDir, "webui-v1-pins.json"), `{
  "version": "2.1.2",
  "url": "https://github.com/stalwartlabs/webui/releases/download/v2.1.2/webui.zip",
  "sha256": "73dd270926cf548ff40a41a8f7a523667df1f2cd665ed680de45711a1c2d04b2",
  "license_sha256": "a7c6bf8df7d8fb707af606599f275e0eb192cd28492c95593b0608ca966c8df1"
}`, 0644)
	write(filepath.Join(assetDir, "webui-v1.3-pins.json"), `{
  "version": "2.3.0",
  "url": "https://github.com/stalwartlabs/webui/releases/download/v2.3.0/webui.zip",
  "sha256": "e3c3510785a4fad4ec2e1d79b501af6240d4bf1aa1b423534415d035dc050f02",
  "license_sha256": "a7c6bf8df7d8fb707af606599f275e0eb192cd28492c95593b0608ca966c8df1"
}`, 0644)
	write(filepath.Join(f.root, "asset-source"), "verified admin asset fixture\n", 0644)
	write(filepath.Join(f.root, "asset-v1-source"), "verified 1.0 admin asset fixture\n", 0644)
	write(filepath.Join(f.root, "asset-v1.3-source"), "verified 1.3 admin asset fixture\n", 0644)
	write(filepath.Join(f.root, "license-source"), "fixture license\n", 0644)
	write(filepath.Join(f.bin, "go"), `#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  build)
    output=''
    while [ "$#" -gt 0 ]; do
      if [ "$1" = -o ]; then output=$2; shift 2; else shift; fi
    done
    [ "$output" = "$RUNNER_TEMP/private-mail-build/private-mail-bootstrap" ] || exit 64
    printf 'synthetic compiler output\n' >"$output"
    ;;
  *) exit 64 ;;
esac
`, 0755)
	write(filepath.Join(f.bin, "curl"), `#!/usr/bin/env bash
set -euo pipefail
output='' url=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) output=$2; shift 2 ;;
    --max-time|--max-filesize|--proto|--proto-redir|--retry|--retry-delay|--connect-timeout|--speed-limit|--speed-time|--retry-max-time) shift 2 ;;
    --disable|--fail|--silent|--show-error|--location|--tlsv1.2|--retry-all-errors) shift ;;
    https://*) url=$1; shift ;;
    *) exit 64 ;;
  esac
done
case "$output" in "$RUNNER_TEMP/"*) ;; *) exit 64 ;; esac
case "$url" in
  https://github.com/stalwartlabs/webui/releases/download/v1.0.11/webui.zip)
    if [ "${FAKE_DOWNLOAD_BAD:-}" = zip ]; then printf 'altered' >"$output"; else cp "$ASSET_FIXTURE_ROOT/asset-source" "$output"; fi ;;
  https://github.com/stalwartlabs/webui/releases/download/v2.1.2/webui.zip)
    cp "$ASSET_FIXTURE_ROOT/asset-v1-source" "$output" ;;
  https://github.com/stalwartlabs/webui/releases/download/v2.3.0/webui.zip)
    cp "$ASSET_FIXTURE_ROOT/asset-v1.3-source" "$output" ;;
  https://raw.githubusercontent.com/stalwartlabs/webui/v1.0.11/LICENSES/AGPL-3.0-only.txt|https://raw.githubusercontent.com/stalwartlabs/webui/v2.1.2/LICENSES/AGPL-3.0-only.txt|https://raw.githubusercontent.com/stalwartlabs/webui/v2.3.0/LICENSES/AGPL-3.0-only.txt)
    if [ "${FAKE_DOWNLOAD_BAD:-}" = license ]; then printf 'altered' >"$output"; else cp "$ASSET_FIXTURE_ROOT/license-source" "$output"; fi ;;
  *) exit 65 ;;
esac
`, 0755)
	return f
}

func (f assetPublicationFixture) run(script string, extra ...string) ([]byte, error) {
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = f.root
	cmd.Env = append(os.Environ(), "PATH="+f.bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"RUNNER_TEMP="+f.runner, "ASSET_FIXTURE_ROOT="+f.root, "FAKE_DOWNLOAD_BAD=", "BASH_ENV=", "ENV=",
		"PINNED_DOWNLOADS_KEPT="+filepath.Join(f.root, "kept"))
	cmd.Env = append(cmd.Env, extra...)
	return cmd.CombinedOutput()
}

func TestBothPublicationPathsStageTheAdministrationArtifacts(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "publish-private-mail-bootstrap.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps    []struct{ Name, Run string }
			Strategy struct {
				Matrix struct {
					Include []struct {
						Runtime, Server, CLI, Image string
						SpamRules                   string `yaml:"spam_rules"`
						Migrate                     string
					}
				}
			}
		}
	}
	if yaml.Unmarshal(data, &workflow) != nil {
		t.Fatal("publication workflow could not be decoded")
	}
	for _, job := range []string{"verify", "publish"} {
		t.Run(job, func(t *testing.T) {
			var script string
			for _, step := range workflow.Jobs[job].Steps {
				if step.Name == "Build static initializer" {
					script = step.Run
				}
			}
			if script == "" {
				t.Fatal("publication producer is missing")
			}
			profiles := workflow.Jobs[job].Strategy.Matrix.Include
			if len(profiles) != 3 {
				t.Fatalf("publication must cover the way back, the deployed and the next version, got %d profiles", len(profiles))
			}
			for i, runtime := range []struct{ version, cli, rulesPath, rulesDigest, asset, image string }{
				{"0.16.27", "1.0.14", spamRulesPath, spamRulesSHA256, "verified admin asset fixture\n", "ghcr.io/devantler-tech/platform-private-mail-bootstrap"},
				{"1.2.1", "2.0.1", spamRulesV1Path, spamRulesV1SHA256, "verified 1.0 admin asset fixture\n", "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate"},
				{"1.3.2", "2.0.2", spamRulesV1Path, spamRulesV1SHA256, "verified 1.3 admin asset fixture\n", "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate"},
			} {
				v1 := runtime.version != "0.16.27"
				t.Run(runtime.version, func(t *testing.T) {
					profile := profiles[i]
					required, err := schemaFor(profile.Runtime)
					if err != nil || required.version != runtime.version || required.cli != runtime.cli {
						t.Fatal("the setup requires other tool versions than its image carries")
					}
					if profile.Runtime != runtime.version || !strings.HasPrefix(profile.Server, "v"+runtime.version+"@sha256:") ||
						!strings.HasPrefix(profile.CLI, runtime.cli+"@sha256:") || profile.Image != runtime.image {
						t.Fatal("runtime must use the matching pinned server, CLI and publication repository")
					}
					f := publicationFixture(t)
					if output, err := f.run(script, "STALWART_RUNTIME="+profile.Runtime,
						"STALWART_SERVER_PIN="+profile.Server, "STALWART_CLI_PIN="+profile.CLI, "SPAM_RULES_PIN="+profile.SpamRules, "STALWART_MIGRATE_PIN="+profile.Migrate); err != nil {
						t.Fatalf("publication producer failed: %v: %s", err, output)
					}
					buildRecipe, err := os.ReadFile(filepath.Join(f.runner, "private-mail-build", "Dockerfile"))
					if err != nil || !strings.Contains(string(buildRecipe), "FROM ghcr.io/stalwartlabs/stalwart:"+profile.Server+"\n") ||
						!strings.Contains(string(buildRecipe), "FROM ghcr.io/stalwartlabs/cli:"+profile.CLI+" AS cli\n") {
						t.Fatal("staged recipe does not select the required server and CLI")
					}
					if strings.Count(string(buildRecipe), "\nADD --checksum=sha256:"+runtime.rulesDigest+" https://github.com/stalwartlabs/spam-filter/releases/") != 1 ||
						strings.Count(string(buildRecipe), " --output "+runtime.rulesPath+"\n") != 1 {
						t.Fatal("staged recipe does not select the spam rules that the plan names")
					}
					stripsServerCapability := strings.Contains(string(buildRecipe), "\nUSER 0\nRUN setcap -r /usr/local/bin/stalwart")
					if stripsServerCapability != v1 {
						t.Fatal("only the candidate recipe must remove Stalwart's privileged-port file capability as root")
					}
					migrator := strings.Contains(string(buildRecipe), "\nCOPY --from=ghcr.io/stalwartlabs/stalwart-migrate:"+profile.Migrate+" --chmod=0755 /usr/local/bin/stalwart-migrate /usr/local/bin/stalwart-migrate\n")
					pinned := strings.HasPrefix("stalwart-migrate "+profile.Migrate, migrationToolVersion+"@sha256:")
					if strings.Contains(string(buildRecipe), "stalwart-migrate") != v1 || migrator != pinned || pinned != v1 {
						t.Fatal("only the candidate recipe must carry the migration tool that the migration requires")
					}
					if v1 {
						if _, err := publicationFixture(t).run(script, "STALWART_RUNTIME="+profile.Runtime, "STALWART_SERVER_PIN="+profile.Server, "STALWART_CLI_PIN="+profile.CLI, "SPAM_RULES_PIN="+profile.SpamRules, "STALWART_MIGRATE_PIN="); err == nil {
							t.Fatal("the candidate was staged without its migration tool")
						}
					}
					for name, want := range map[string]string{"webui.zip": runtime.asset, "webui.LICENSE": "fixture license\n"} {
						got, err := os.ReadFile(filepath.Join(f.runner, "private-mail-build", name))
						if err != nil || string(got) != want {
							t.Fatalf("publication did not stage the selected administration artifact %s", name)
						}
					}
				})
			}
		})
	}
}

func TestAssetStagingRefusesAlteredDownloadsWithoutPublishedFiles(t *testing.T) {
	for _, bad := range []string{"zip", "license"} {
		t.Run(bad, func(t *testing.T) {
			f := publicationFixture(t)
			output := filepath.Join(f.runner, "private-mail-build")
			if err := os.Mkdir(output, 0755); err != nil {
				t.Fatal(err)
			}
			if _, err := f.run(`bash scripts/private-mail-config/stage-webui.sh "$RUNNER_TEMP/private-mail-build"`, "FAKE_DOWNLOAD_BAD="+bad); err == nil {
				t.Fatal("altered administration download was staged successfully")
			}
			for _, name := range []string{"webui.zip", "webui.LICENSE", "webui.SOURCE"} {
				if _, err := os.Lstat(filepath.Join(output, name)); !os.IsNotExist(err) {
					t.Fatal("a rejected download left a published administration artifact")
				}
			}
			left, err := filepath.Glob(filepath.Join(output, ".webui-stage.*"))
			if err != nil || len(left) != 0 {
				t.Fatal("rejected download temporary files were not cleaned")
			}
		})
	}
}

func TestAssetStagingPreservesExistingBuildArtifacts(t *testing.T) {
	for _, existing := range []string{"webui.zip", "webui.LICENSE", "webui.SOURCE"} {
		t.Run(existing, func(t *testing.T) {
			f := publicationFixture(t)
			output := filepath.Join(f.runner, "private-mail-build")
			if err := os.Mkdir(output, 0755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(output, existing)
			if err := os.WriteFile(path, []byte("pre-existing artifact\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := f.run(`bash scripts/private-mail-config/stage-webui.sh "$RUNNER_TEMP/private-mail-build"`); err == nil {
				t.Fatal("staging overwrote an existing build artifact")
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != "pre-existing artifact\n" {
				t.Fatal("existing artifact contents changed")
			}
			for _, name := range []string{"webui.zip", "webui.LICENSE", "webui.SOURCE"} {
				if name != existing {
					if _, err := os.Lstat(filepath.Join(output, name)); !os.IsNotExist(err) {
						t.Fatal("refused output reuse left new publication artifacts")
					}
				}
			}
		})
	}
}
