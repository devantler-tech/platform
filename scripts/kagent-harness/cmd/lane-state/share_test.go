package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// lastingSignIn is a sign-in in Codex's shape whose access token ends at ends.
// None of it is a real credential.
func lastingSignIn(ends time.Time) string {
	token := func(claims string) string {
		part := base64.RawURLEncoding.EncodeToString
		return part([]byte(`{"alg":"none"}`)) + "." + part([]byte(claims)) + "." + part([]byte("test"))
	}
	account := `"https://api.openai.com/auth":{"chatgpt_plan_type":"pro","chatgpt_user_id":"user","chatgpt_account_id":"account"}`
	return fmt.Sprintf(`{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"id_token":%q,"access_token":%q,"refresh_token":"stored-refresh","account_id":"account"},"last_refresh":%q}`,
		token(fmt.Sprintf(`{"email":"agent@example.com",%s}`, account)), token(fmt.Sprintf(`{"exp":%d,%s}`, ends.Unix(), account)),
		time.Now().UTC().Format(time.RFC3339))
}

func TestARunSharesOnlyASignInThatLastsLonger(t *testing.T) {
	long := time.Now().Add(48 * time.Hour)
	short := time.Now().Add(4 * time.Hour)
	for name, tc := range map[string]struct {
		setting, signIn string
		shared          bool
		fact            string
	}{
		"lasts longer than a run":   {"5h", lastingSignIn(long), true, "used as a copy that cannot renew it"},
		"ends while a run can work": {"5h", lastingSignIn(short), false, "held for the whole run"},
		"already ended":             {"5h", lastingSignIn(time.Now().Add(-time.Hour)), false, "held for the whole run"},
		"end not known":             {"5h", storedSignIn, false, "its end is not known"},
		"no setting":                {"", lastingSignIn(long), false, "held for the whole run"},
		"setting is no duration":    {"soon", lastingSignIn(long), false, "is no duration"},
		"setting is not positive":   {"0s", lastingSignIn(long), false, "is no duration"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(signInShareVariable, tc.setting)
			f := newSignInFixture(t, tc.signIn)
			seen := `cp "$CODEX_HOME/auth.json" "$TEST_SEEN"` + "\n"
			path := t.TempDir() + "/seen"
			t.Setenv("TEST_SEEN", path)
			output, err := f.run(t.Context(), seen+emitNativeCompletion, io.Discard)
			if err != nil || !strings.Contains(output, rootCompleted) {
				t.Fatalf("the run failed: %v", err)
			}
			got, err := readPrivate(path)
			if err != nil {
				t.Fatal(err)
			}
			if holds := strings.Contains(string(got), "stored-refresh"); holds == tc.shared {
				t.Errorf("the run's files hold the refresh token: %t, shared: %t", holds, tc.shared)
			}
			// Either way nothing changed, so nothing is saved, and the lease is given back once.
			f.assertSignIn(t, tc.signIn, 0, 1)
			f.assertCleaned(t)
			events := f.log.list()
			released, started := slices.Index(events, "sign-in release"), slices.Index(events, "memory lock")
			if (released < started) != tc.shared {
				t.Errorf("the lease was given back at the wrong time: %q", events)
			}
			session := &signInSession{path: f.home + "/auth.json", notice: io.Discard}
			if tc.shared {
				return
			}
			if _, err := session.share(t.Context(), []byte(tc.signIn), time.Now()); err != nil || !strings.Contains(session.fact, tc.fact) {
				t.Errorf("the report says %q (%v)", session.fact, err)
			}
		})
	}
}

// The copy differs from the stored sign-in in nothing but the refresh token,
// which has to stay as a field.
func TestTheCopyKeepsTheRestOfTheSignIn(t *testing.T) {
	stored := lastingSignIn(time.Now().Add(time.Hour))
	copied, err := withoutRefreshToken([]byte(stored))
	if err != nil {
		t.Fatal(err)
	}
	var want, got map[string]any
	if json.Unmarshal([]byte(stored), &want) != nil || json.Unmarshal(copied, &got) != nil {
		t.Fatal("not JSON")
	}
	want["tokens"].(map[string]any)["refresh_token"] = ""
	if fmt.Sprint(want) != fmt.Sprint(got) {
		t.Errorf("got %v, want %v", got, want)
	}
	if isSignIn(copied) {
		t.Error("the copy could be saved as a sign-in")
	}
}

// Whatever a run does with its copy, the stored sign-in stays as it was: also
// when the run fails, and when it puts a full sign-in in the copy's place.
func TestACopyNeverReachesTheStore(t *testing.T) {
	t.Setenv(signInShareVariable, "5h")
	stored := lastingSignIn(time.Now().Add(48 * time.Hour))
	for name, script := range map[string]string{
		"replaced": refreshSignIn + emitNativeCompletion,
		"failed":   refreshSignIn + "exit 1",
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignInFixture(t, stored)
			if _, err := f.run(t.Context(), script, io.Discard); (err != nil) != (name == "failed") {
				t.Fatal(err)
			}
			f.assertSignIn(t, stored, 0, 1)
			f.assertCleaned(t)
		})
	}
}

// While one run works with a copy, another takes the sign-in, renews it and
// saves it. Neither waits for the other.
func TestARunRenewsTheSignInWhileAnotherUsesACopy(t *testing.T) {
	t.Setenv(signInShareVariable, "5h")
	f := newSignInFixture(t, lastingSignIn(time.Now().Add(48*time.Hour)))
	first, err := openSignIn(t.Context(), f.signIn.url, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !first.shared {
		t.Fatal("the first run holds the sign-in")
	}
	t.Setenv(signInShareVariable, "")
	t.Setenv("CODEX_HOME", t.TempDir())
	second, err := openSignIn(t.Context(), f.signIn.url, io.Discard)
	if err != nil {
		t.Fatalf("the second run did not get the sign-in: %v", err)
	}
	if err := writeNew(second.path, []byte(refreshedSignIn)); err != nil {
		t.Fatal(err)
	}
	if err := second.close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := first.close(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.assertSignIn(t, refreshedSignIn, 1, 2)
}

// A run's record never shows the refresh token, although its files lack it.
func TestTheRecordOfACopyHidesTheRefreshTokenToo(t *testing.T) {
	t.Setenv(signInShareVariable, "5h")
	f := newSignInFixture(t, lastingSignIn(time.Now().Add(48*time.Hour)))
	session, err := openSignIn(t.Context(), f.signIn.url, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.close(t.Context()) })
	if !slices.Contains(session.secrets(), "stored-refresh") || !strings.Contains(session.fact, "used as a copy") {
		t.Errorf("hidden: %d values, the report says %q", len(session.secrets()), session.fact)
	}
}
