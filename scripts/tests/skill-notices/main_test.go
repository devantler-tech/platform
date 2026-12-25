// Package notices checks that every agent skill installed from outside devantler-tech is
// listed in the third-party notices with its upstream's license.
package notices

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const agents = "../../../.agents"

var skillUpstream = regexp.MustCompile(`(?m)^\s+github-repo:\s*["']?https://github\.com/([^\s"']+)`)

func read(t *testing.T, path ...string) string {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(append([]string{agents}, path...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

func TestEveryThirdPartySkillHasANotice(t *testing.T) {
	const file = "THIRD-PARTY-NOTICES.md"
	notices := read(t, file)
	skills, err := os.ReadDir(filepath.Join(agents, "skills"))
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, skill := range skills {
		if !skill.IsDir() {
			continue
		}
		upstream := skillUpstream.FindStringSubmatch(read(t, "skills", skill.Name(), "SKILL.md"))
		if upstream == nil {
			t.Errorf("skill %s names no upstream in metadata.github-repo", skill.Name())
			continue
		}
		if strings.HasPrefix(upstream[1], "devantler-tech/") {
			continue
		}
		checked++
		if !strings.Contains(notices, "\n| `"+skill.Name()+"` | ["+upstream[1]+"](") {
			t.Errorf("%s has no row for skill %s from %s", file, skill.Name(), upstream[1])
		}
		if !strings.Contains(notices, "\n## "+upstream[1]+"\n") {
			t.Errorf("%s has no section with the license of %s", file, upstream[1])
		}
	}
	if checked == 0 {
		t.Error("found no third-party skills to check")
	}
}
