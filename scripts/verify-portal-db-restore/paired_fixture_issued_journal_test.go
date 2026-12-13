package main

import (
	"strings"
	"testing"
)

func TestReadPairedFixtureIssuedJournal(t *testing.T) {
	for _, name := range []string{
		"current session", "legacy credential", "foreign run", "wrong bucket", "wrong control", "group readable", "symlink", "hard link",
	} {
		t.Run(name, func(t *testing.T) {
			_, runner, receipt, custody, _ := fixtureJournalProjectionInputs(t)
			if name != "legacy credential" {
				useFixtureJournalSessions(&custody, receipt.Run)
			}
			scope := pairedPolicyDigest([]byte(custody.Account + "/" + custody.Bucket))
			control := pairedPolicyDigest([]byte(custody.Account + "/" + custody.ControlBucket))
			run := receipt.Run
			filename := fixtureIssuedJournalFile
			if name == "symlink" || name == "hard link" {
				filename = "other-credential.json"
			}
			if err := writePrivateFixtureJournal(runner, filename, custody); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "foreign run":
				run = "5679"
			case "wrong bucket":
				scope = strings.Repeat("3", 64)
			case "wrong control":
				control = strings.Repeat("4", 64)
			case "group readable":
				if err := runner.Chmod(filename, 0640); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := runner.Symlink(filename, fixtureIssuedJournalFile); err != nil {
					t.Fatal(err)
				}
			case "hard link":
				if err := runner.Link(filename, fixtureIssuedJournalFile); err != nil {
					t.Fatal(err)
				}
			}
			got, err := readPairedFixtureIssuedJournal(runner, run, scope, control)
			if name == "current session" {
				if err != nil || got.Writer.SessionToken != custody.Writer.SessionToken || got.Reader.SessionToken != custody.Reader.SessionToken {
					t.Fatal("run-bound sessions were refused or changed")
				}
			} else if err == nil {
				t.Fatal("unsafe or unrelated custody was admitted")
			}
		})
	}
}
