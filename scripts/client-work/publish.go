package clientwork

import (
	"context"

	"github.com/google/go-github/v88/github"
)

// Change is the whole author interface. The author supplies no URL, Git
// command, credentials, base, head, commit, permissions or API request body.
type Change struct {
	Action      string
	Path        string
	Content     []byte
	Title, Body string
}

func (t *Turn) permitted(ctx context.Context, change Change) bool {
	if change.Action == "branch" {
		return t.tip == "" && t.project.Pull == 0
	}
	if t.tip == "" {
		return false
	}
	switch change.Action {
	case "put":
		if !ordinary(change.Path) || change.Content == nil || len(change.Content) > 1<<20 {
			return false
		}
	case "open":
		if t.project.Pull != 0 || change.Title == "" {
			return false
		}
	case "update":
		return change.Title != "" && t.project.Pull > 0 && t.checkDraft(ctx)
	default:
		return false
	}
	if t.project.Pull > 0 {
		return t.checkDraft(ctx)
	}
	ref, _, err := t.client.Git.GetRef(ctx, owner, t.repo(), "heads/"+t.head)
	return err == nil && ref.GetRef() == "refs/heads/"+t.head && ref.GetObject().GetSHA() == t.tip
}

// Publish performs at most one write. Only the trusted caller may hold the
// transport. Require a sole writer on the work ref. GitHub's Contents API
// compares the file SHA, not the branch tip. Reconcile ambiguous responses
// against the portal and GitHub before any fresh attempt.
func (t *Turn) Publish(ctx context.Context, change Change, renew Renew) (pull int, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	defer func() {
		if err != nil {
			t.client = nil
		}
	}()
	if t.client == nil || t.files == nil {
		return 0, errClosed
	}
	ctx, cancel := t.window(ctx)
	defer cancel()
	if ctx.Err() != nil || !t.permitted(ctx, change) || t.renew(ctx, renew) != nil {
		return 0, errClosed
	}
	c, repo := t.client, t.repo()
	switch change.Action {
	case "branch":
		ref, _, err := c.Git.CreateRef(ctx, owner, repo, github.CreateRef{
			Ref: "refs/heads/" + t.head, SHA: t.project.Commit,
		})
		if err != nil || ref.GetRef() != "refs/heads/"+t.head || ref.GetObject().GetSHA() != t.project.Commit {
			return 0, errClosed
		}
		t.tip = t.project.Commit
	case "put":
		opts := &github.RepositoryContentFileOptions{
			Message: github.Ptr("Update project file for review"), Branch: &t.head, Content: change.Content,
		}
		if old, exists := t.files[change.Path]; exists {
			opts.SHA = &old
		}
		result, _, err := c.Repositories.CreateFile(ctx, owner, repo, change.Path, opts)
		if err != nil || !sha.MatchString(result.GetContent().GetSHA()) || !sha.MatchString(result.Commit.GetSHA()) {
			return 0, errClosed
		}
		t.files[change.Path] = result.Content.GetSHA()
		t.tip = result.Commit.GetSHA()
	case "open":
		pr, _, err := c.PullRequests.Create(ctx, owner, repo, &github.NewPullRequest{
			Title: &change.Title, Body: &change.Body, Draft: github.Ptr(true),
			Base: github.Ptr("main"), Head: &t.head,
		})
		if err != nil || !t.draft(pr) {
			return 0, errClosed
		}
		t.project.Pull = pr.GetNumber()
	case "update":
		pr, _, err := c.PullRequests.Edit(ctx, owner, repo, t.project.Pull, &github.PullRequest{
			Title: &change.Title, Body: &change.Body,
		})
		if err != nil || !t.draft(pr) || pr.GetNumber() != t.project.Pull {
			return 0, errClosed
		}
	default:
		return 0, errClosed
	}
	return t.project.Pull, nil
}
