package clientwork

import (
	"context"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/go-github/v88/github"
)

const owner = "devantler-tech"

// Paths also form Contents API URL suffixes. Use a deliberately narrow
// portable subset. No aliases, controller paths, hooks or URL syntax.
var filePath = regexp.MustCompile(`^[a-zA-Z0-9_./-]{1,512}$`)

func ordinary(path string) bool {
	if !fs.ValidPath(path) || path == "." || !filePath.MatchString(path) {
		return false
	}
	for part := range strings.SplitSeq(strings.ToLower(path), "/") {
		if strings.HasPrefix(part, ".git") || strings.HasSuffix(part, ".") {
			return false
		}
	}
	return true
}

// Checkout reads one reviewed commit through go-github. The sink writes
// bytes as ordinary files into a newly created, still idle sandbox using
// WriteFile. Never extract an archive into the caller, follow a tree URL,
// resolve a submodule, run hooks or restore a home directory.
func (t *Turn) Checkout(ctx context.Context, write func(context.Context, string, []byte) error) (err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	defer func() {
		if err != nil {
			t.client = nil
		}
	}()
	if t.client == nil || t.files != nil || write == nil {
		return errClosed
	}
	ctx, cancel := t.window(ctx)
	defer cancel()
	if ctx.Err() != nil {
		return errClosed
	}
	if t.project.Pull != 0 {
		t.tip = t.project.Commit
		if !t.checkDraft(ctx) {
			return errClosed
		}
	}
	git := t.client.Git
	commit, _, err := git.GetCommit(ctx, owner, t.repo(), t.project.Commit)
	if err != nil || commit.GetSHA() != t.project.Commit || !sha.MatchString(commit.GetTree().GetSHA()) {
		return errClosed
	}
	tree, _, err := git.GetTree(ctx, owner, t.repo(), commit.Tree.GetSHA(), true)
	if err != nil || tree.GetSHA() != commit.Tree.GetSHA() || tree.Truncated == nil || tree.GetTruncated() {
		return errClosed
	}

	// Validate the full tree before the first transfer. Omit .github policy
	// and Git configuration. Cap total data and requests on this first trial.
	files := make(map[string]string)
	remaining := 32 << 20
	for _, entry := range tree.Entries {
		path := entry.GetPath()
		if entry.GetType() == "tree" && entry.GetMode() == "040000" {
			continue
		}
		if entry.GetType() != "blob" || (entry.GetMode() != "100644" && entry.GetMode() != "100755") {
			return errClosed
		}
		if strings.HasPrefix(path, ".github/") || filepath.Base(path) == ".gitignore" || filepath.Base(path) == ".gitattributes" {
			continue
		}
		if !ordinary(path) || files[path] != "" || !sha.MatchString(entry.GetSHA()) ||
			entry.Size == nil || entry.GetSize() < 0 || entry.GetSize() > remaining || len(files) >= 500 {
			return errClosed
		}
		remaining -= entry.GetSize()
		files[path] = entry.GetSHA()
	}
	if len(files) == 0 {
		return errClosed
	}
	for _, entry := range tree.Entries {
		path := entry.GetPath()
		if entry.GetType() != "blob" || files[path] == "" {
			continue
		}
		data, _, err := git.GetBlobRaw(ctx, owner, t.repo(), files[path])
		if err != nil || len(data) != entry.GetSize() || ctx.Err() != nil || write(ctx, path, data) != nil || ctx.Err() != nil {
			return errClosed
		}
	}
	t.files = files
	return nil
}

func (t *Turn) draft(pr *github.PullRequest) bool {
	return pr.GetNumber() > 0 && pr.GetDraft() && pr.GetState() == "open" &&
		pr.GetHead().GetRef() == t.head && pr.GetBase().GetRef() == "main" &&
		pr.Head.GetSHA() == t.tip && pr.Head.GetRepo().GetID() == t.project.RepositoryID &&
		pr.Base.GetRepo().GetID() == t.project.RepositoryID
}

func (t *Turn) checkDraft(ctx context.Context) bool {
	pr, _, err := t.client.PullRequests.Get(ctx, owner, t.repo(), t.project.Pull)
	return err == nil && pr.GetNumber() == t.project.Pull && t.draft(pr)
}
