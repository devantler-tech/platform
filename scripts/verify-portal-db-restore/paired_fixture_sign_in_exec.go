package main

// cspell:words buildinfo devantler noclobber

import (
	"bytes"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"io"
	"os"
	"runtime"
)

// The pod's program volume has the same limit.
const restoredSignInProgramLimit = 32 << 20

const restoredSignInExec = `set -eu
test "${FIXTURE_POD_UID:?}" = "$1"
umask 077
set -o noclobber
program=` + restoredSignInProgramDir + `/verify-paired-fixture
cat > "$program"
printf '%s  %s\n' "$2" "$program" | sha256sum -c - >/dev/null
chmod 500 "$program"
exec "$program" --probe-paired-fixture-sign-in`

type restoredSignInResult struct {
	Run                  string `json:"run"`
	Source               string `json:"source"`
	PodUID               string `json:"podUid"`
	RemovedRejected      bool   `json:"removedRejected"`
	ControlWorkspace     string `json:"controlWorkspace"`
	OperatorAccessDenied bool   `json:"operatorAccessDenied"`
}

func restoredSignInSuccess(run, source, podUID string) restoredSignInResult {
	return restoredSignInResult{run, source, podUID, true, "fictional-shared", true}
}

func restoredSignInSelfExecutable(source string) ([]byte, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, refusal{"fixture-sign-in-program"}
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, refusal{"fixture-sign-in-program"}
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > restoredSignInProgramLimit {
		return nil, refusal{"fixture-sign-in-program-size"}
	}
	program, err := io.ReadAll(io.LimitReader(file, restoredSignInProgramLimit+1))
	if err != nil || len(program) > restoredSignInProgramLimit {
		return nil, refusal{"fixture-sign-in-program-read"}
	}
	if !restoredSignInProgramMatches(program, source, runtime.GOARCH) {
		return nil, refusal{"fixture-sign-in-program-source"}
	}
	return program, nil
}

func restoredSignInProgramMatches(program []byte, source, arch string) bool {
	info, err := buildinfo.Read(bytes.NewReader(program))
	if err != nil || info.Path != "github.com/devantler-tech/platform/scripts/verify-portal-db-restore" {
		return false
	}
	settings := make(map[string]string, len(info.Settings))
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	return commit.MatchString(source) && settings["GOOS"] == "linux" && settings["GOARCH"] == arch &&
		settings["CGO_ENABLED"] == "0" && settings["vcs.revision"] == source && settings["vcs.modified"] == "false"
}

func (k client) executeRestoredSignInProbe(run, source, uid string, program []byte) (restoredSignInResult, error) {
	if !digits.MatchString(run) || !commit.MatchString(source) || !uuid.MatchString(uid) ||
		len(program) == 0 || len(program) > restoredSignInProgramLimit {
		return restoredSignInResult{}, refusal{"fixture-sign-in-exec-binding"}
	}
	digest := sha256.Sum256(program)
	out, err := k.call(pairedRestoreNamespace+run, program, "exec", "--request-timeout=240s",
		"--stdin", "pod/"+pairedFixtureSignInProbe, "-c", "probe", "--",
		"sh", "-ec", restoredSignInExec, "fixture-sign-in", uid, hex.EncodeToString(digest[:]))
	var result restoredSignInResult
	if err != nil || !readPairedRestoreInput(bytes.NewReader(out), &result) || result != restoredSignInSuccess(run, source, uid) {
		return restoredSignInResult{}, refusal{"fixture-sign-in-result"}
	}
	return result, nil
}
