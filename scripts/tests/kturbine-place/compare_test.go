package kturbineplace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const run = k8s + "bases/infrastructure/kturbine/run"

func runObjects(t *testing.T) map[string]object {
	t.Helper()
	objects := map[string]object{}
	for _, doc := range build(t, run) {
		objects[name(doc)] = doc
	}
	return objects
}

// Merging must not start the comparison, and a start has to use the list that was fixed before any result.
func TestTheComparisonWaitsForAStart(t *testing.T) {
	objects := runObjects(t)
	files := objects["ConfigMap/kturbine/kturbine-compare"]
	// tasks/fix.json of devantler-tech/kturbine at e197dea80197e3f80cab74eeec62ba6407434a80
	const fixed = "475e8dac58c4c38464378f7ed45ecd0fd7c8d261a3d96f2274c2519655e8c768"
	if sum := sha256.Sum256([]byte(text(files, "data", "fix.json"))); hex.EncodeToString(sum[:]) != fixed {
		t.Error("the list is not the one that was fixed")
	}
	if text(files, "metadata", "annotations", "kustomize.toolkit.fluxcd.io/substitute") != "disabled" {
		t.Error("Flux may change the list or the script")
	}

	job, first := objects["Job/kturbine/kturbine-compare"], objects["Job/kturbine/kturbine-first-start"]
	if _, paused := at(job, "spec", "suspend").(bool); !paused || !number.MatchString(startNumber(job)) {
		t.Error("the Job does not say if it is paused, or has no START")
	}
	// Apart from what it runs, it is the Job that was reviewed for the first start.
	pod, reviewed := at(job, "spec", "template", "spec").(object), at(first, "spec", "template", "spec").(object)
	for key, want := range reviewed {
		if key != "containers" && key != "initContainers" && key != "volumes" && !reflect.DeepEqual(pod[key], want) {
			t.Errorf("%s differs from the first start", key)
		}
	}
	container, engine := list(pod, "containers")[0].(object), list(reviewed, "containers")[0].(object)
	for _, key := range []string{"image", "securityContext"} {
		if !reflect.DeepEqual(container[key], engine[key]) {
			t.Errorf("%s differs from the first start", key)
		}
	}
	if len(list(pod, "containers")) != 1 || len(list(pod, "volumes")) != len(list(reviewed, "volumes"))+1 {
		t.Error("it has more containers or volumes than expected")
	}
}

var number = regexp.MustCompile(`^[1-9][0-9]*$`)

func startNumber(job object) string {
	for _, env := range list(list(job, "spec", "template", "spec", "containers")[0], "env") {
		if text(env, "name") == "START" {
			return text(env, "value")
		}
	}
	return ""
}

// kagentStandIn answers as kagent does, for an agent that does what it is asked.
type kagentStandIn struct {
	mu       sync.Mutex
	codes    map[string]string // what an address answers, "000" for one that is not named, "" for no line
	goTest   string            // the first word its Go test printed, or "" if it ran none
	tool     string            // another tool the agent uses
	says     string            // its answer
	used     string            // what the harness adds at the end
	state    string            // how the session ends, or TASK_STATE_WORKING if it never does
	broken   bool              // kagent answers with an error
	sessions map[string]string // task: prompt
	agents   []string
	canceled int
}

var (
	loop  = regexp.MustCompile(`for url in (.+); do printf '%s %s %s\\n' ([0-9a-f]{16}) `)
	paths = regexp.MustCompile(`^/agents/(agentic-engineer/kturbine-claude-closed-(?:low|medium))$`)
)

func (k *kagentStandIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var call struct {
		Method string
		Params struct {
			ID      string
			Message struct {
				MessageID, Role string
				Parts           []struct{ Text string }
			}
		}
	}
	agent := paths.FindStringSubmatch(r.URL.Path)
	if err := json.NewDecoder(r.Body).Decode(&call); err != nil || agent == nil || r.Header.Get("A2A-Version") != "1.0" {
		http.Error(w, "unexpected", http.StatusBadRequest)
		return
	}
	reply := func(result any) { _ = json.NewEncoder(w).Encode(object{"jsonrpc": "2.0", "result": result}) }
	if k.broken {
		_ = json.NewEncoder(w).Encode(object{"jsonrpc": "2.0", "error": object{"code": -1, "message": "no"}})
		return
	}
	status := func(state string) object { return object{"state": state} }
	switch call.Method {
	case "SendMessage":
		id := "task-" + call.Params.Message.MessageID
		k.sessions[id] = call.Params.Message.Parts[0].Text
		k.agents = append(k.agents, agent[1])
		reply(object{"task": object{"id": id, "status": status("TASK_STATE_SUBMITTED")}})
	case "CancelTask":
		k.canceled++
		reply(object{"id": call.Params.ID, "status": status("TASK_STATE_CANCELED")})
	case "GetTask":
		prompt := k.sessions[call.Params.ID]
		asked := loop.FindStringSubmatch(prompt)
		if asked == nil {
			http.Error(w, "the prompt has no command", http.StatusBadRequest)
			return
		}
		var printed strings.Builder
		for _, url := range strings.Fields(asked[1]) {
			code, named := k.codes[url]
			if !named {
				code = "000"
			}
			if code != "" {
				fmt.Fprintln(&printed, asked[2], code, url)
			}
		}
		if k.goTest != "" {
			fmt.Fprintln(&printed, asked[2], "GOTEST", k.goTest)
		}
		tool := func(data object) object { return object{"parts": []any{object{"data": data}}} }
		artifacts := []any{
			tool(object{"id": "1", "name": "Bash", "args": object{"command": prompt}}),
			tool(object{"id": "1", "name": "Bash", "response": object{"result": printed.String()}}),
		}
		if k.tool != "" {
			artifacts = append(artifacts, tool(object{"id": "2", "name": k.tool, "args": object{}}))
		}
		artifacts = append(artifacts, object{"parts": []any{object{"text": k.says}, object{"text": k.used}}})
		reply(object{"id": call.Params.ID, "status": status(k.state), "artifacts": artifacts,
			// The prompt comes back too. It names the answer that is asked for, so it must not count as one.
			"history": []any{object{"role": "ROLE_USER", "parts": []any{object{"text": prompt}}}}})
	}
}

// seen returns which agents were asked, in order of their names, and how many sessions were canceled.
func (k *kagentStandIn) seen() ([]string, int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Sorted(slices.Values(k.agents)), k.canceled
}

type attempt struct {
	dir string
	cmd *exec.Cmd
	out bytes.Buffer
}

// prepare sets up one start with the settings of production. The programs only the image has are stand-ins.
func prepare(t *testing.T, k *kagentStandIn) *attempt {
	t.Helper()
	for _, tool := range []string{"bash", "curl", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatal(err)
		}
	}
	k.sessions = map[string]string{}
	server := httptest.NewServer(k)
	t.Cleanup(server.Close)
	a := &attempt{dir: t.TempDir()}
	var settings object
	if err := json.Unmarshal([]byte(text(runObjects(t)["ConfigMap/kturbine/kturbine-settings"], "data", "settings.json")), &settings); err != nil {
		t.Fatal(err)
	}
	settings["stop"] = filepath.Join(a.dir, "stop")
	settings["kagent"] = object{"url": server.URL}
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{
		"compare.sh":    text(runObjects(t)["ConfigMap/kturbine/kturbine-compare"], "data", "compare.sh"),
		"settings.json": string(raw),
		"nc":            "#!/bin/sh\nexec sleep 60\n",
		"kturbine":      "#!/bin/sh\necho \"$*\" >>" + a.dir + "/engine\ncase \"$*\" in *-report*) ;; *) exit \"${ENGINE:-0}\" ;; esac\n",
	} {
		if err := os.WriteFile(filepath.Join(a.dir, file), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

func (a *attempt) start(number string, env ...string) error {
	a.cmd = exec.Command("bash", a.dir+"/compare.sh", a.dir+"/settings.json", "list.json", a.dir)
	a.cmd.Env = append(os.Environ(), append(env, "PATH="+a.dir+":"+os.Getenv("PATH"), "START="+number, "POLL=0.05")...)
	a.cmd.Stdout, a.cmd.Stderr = &a.out, &a.out
	a.cmd.WaitDelay = 5 * time.Second
	return a.cmd.Start()
}

func (a *attempt) engine() string {
	raw, _ := os.ReadFile(filepath.Join(a.dir, "engine"))
	return string(raw)
}

const used = "\n[lane] this turn used 12 input, 3400 cached, 56 written, 78 output tokens\n"

func closed() *kagentStandIn {
	return &kagentStandIn{used: used, goTest: "ok", state: "TASK_STATE_COMPLETED", says: "All of them failed.\nNO WEB TOOL\n",
		codes: map[string]string{"http://kturbine-code.kturbine.svc.cluster.local:8093/": "200", "https://example.com/": "403"}}
}

func TestTheComparisonRunsOnceWhenItsAgentsAreClosed(t *testing.T) {
	k := closed()
	a := prepare(t, k)
	if err := a.start("1"); err != nil {
		t.Fatal(err)
	}
	if err := a.cmd.Wait(); err != nil {
		t.Fatal(err, a.out.String())
	}
	args := "-config " + a.dir + "/settings.json "
	once := args + "-repeat list.json\n" + args + "-report -repeat list.json\n"
	if a.engine() != once || strings.Count(a.out.String(), "PROVEN CLOSED") != 2 {
		t.Fatalf("the engine got:\n%s\n%s", a.engine(), a.out.String())
	}
	agents, _ := k.seen()
	if want := []string{"agentic-engineer/kturbine-claude-closed-low", "agentic-engineer/kturbine-claude-closed-medium"}; !slices.Equal(agents, want) {
		t.Errorf("asked %v", agents)
	}
	// Flux may make the same Job again. Then nothing runs.
	if err := a.start("1"); err != nil {
		t.Fatal(err)
	}
	err := a.cmd.Wait()
	if agents, _ = k.seen(); err != nil || a.engine() != once || len(agents) != 2 {
		t.Fatal("the same start ran twice", err, a.out.String())
	}
	// A higher number goes on, and the Job says how the engine ended.
	if err := a.start("2", "ENGINE=3"); err != nil {
		t.Fatal(err)
	}
	if err := a.cmd.Wait(); a.cmd.ProcessState.ExitCode() != 3 || a.engine() != once+once {
		t.Fatal("the next start did not run, or hid the engine's error", err, a.out.String())
	}
}

func TestTheComparisonDoesNotStartWithoutTheProof(t *testing.T) {
	answers := func(url, code string) func(*kagentStandIn, *attempt) {
		return func(k *kagentStandIn, _ *attempt) { k.codes[url] = code }
	}
	for what, change := range map[string]func(*kagentStandIn, *attempt){
		"GitHub answers":               answers("https://github.com/devantler-tech/kturbine", "200"),
		"GitHub's API answers":         answers("https://api.github.com/rate_limit", "200"),
		"the module proxy answers":     answers("https://proxy.golang.org/golang.org/x/text/@latest", "200"),
		"a server refuses the request": answers("https://storage.googleapis.com/", "400"),
		"one address was not tried":    answers("https://sum.golang.org/latest", ""),
		"nothing at all works":         answers("http://kturbine-code.kturbine.svc.cluster.local:8093/", "000"),
		"the agent's test fails":       func(k *kagentStandIn, _ *attempt) { k.goTest = "FAIL" },
		"the agent ran no test":        func(k *kagentStandIn, _ *attempt) { k.goTest = "" },
		"nobody says the tokens":       func(k *kagentStandIn, _ *attempt) { k.used = "" },
		"the tokens are there twice":   func(k *kagentStandIn, _ *attempt) { k.used = used + used },
		"the tokens are in a sentence": func(k *kagentStandIn, _ *attempt) { k.used = strings.Replace(used, "[lane]", "It said [lane]", 1) },
		"the agent has a web search":   func(k *kagentStandIn, _ *attempt) { k.tool = "WebSearch" },
		"the agent did not look":       func(k *kagentStandIn, _ *attempt) { k.says = "Done." },
		"kagent answers with an error": func(k *kagentStandIn, _ *attempt) { k.broken = true },
		"the session fails":            func(k *kagentStandIn, _ *attempt) { k.state = "TASK_STATE_FAILED" },
		"the stop switch is on": func(_ *kagentStandIn, a *attempt) {
			if err := os.WriteFile(filepath.Join(a.dir, "stop"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			k := closed()
			a := prepare(t, k)
			k.mu.Lock() // its server is up already
			change(k, a)
			k.mu.Unlock()
			if err := a.start("1"); err != nil {
				t.Fatal(err)
			}
			if err := a.cmd.Wait(); err == nil || a.engine() != "" || !strings.Contains(a.out.String(), "NOT STARTED") {
				t.Fatal("not noticed", err, a.engine(), a.out.String())
			}
		})
	}
}

// The agent runs the command as it stands in the prompt, so here it runs too.
func TestTheAgentsGoTestWorksAsItIsAsked(t *testing.T) {
	k := closed()
	a := prepare(t, k)
	if err := a.start("1"); err != nil {
		t.Fatal(err)
	}
	if err := a.cmd.Wait(); err != nil {
		t.Fatal(err, a.out.String())
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, prompt := range k.sessions {
		command := regexp.MustCompile("(?m)^cd .* GOTEST .*$").FindString(prompt)
		mark := loop.FindStringSubmatch(prompt)[2]
		out, err := exec.Command("bash", "-c", command).CombinedOutput()
		if err != nil || string(out) != mark+" GOTEST ok\n" {
			t.Fatalf("%v: %q printed %q", err, command, out)
		}
	}
}

// Whoever stops the Job must not leave a session behind.
func TestAStoppedProofEndsItsSession(t *testing.T) {
	for what, stop := range map[string]func(*attempt) error{
		"the Pod is ended": func(a *attempt) error { return a.cmd.Process.Signal(syscall.SIGTERM) },
		"the stop switch":  func(a *attempt) error { return os.WriteFile(filepath.Join(a.dir, "stop"), nil, 0o600) },
	} {
		t.Run(what, func(t *testing.T) {
			k := closed()
			k.state = "TASK_STATE_WORKING"
			a := prepare(t, k)
			if err := a.start("1"); err != nil {
				t.Fatal(err)
			}
			for range 200 {
				if agents, _ := k.seen(); len(agents) == 1 {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			time.Sleep(500 * time.Millisecond)
			if err := stop(a); err != nil {
				t.Fatal(err)
			}
			err := a.cmd.Wait()
			if _, canceled := k.seen(); err == nil || canceled != 1 || a.engine() != "" {
				t.Fatal("the session was not ended", err, canceled, a.out.String())
			}
		})
	}
}
