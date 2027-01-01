package clientwork_test

import (
	"context"
	"slices"
	"testing"
)

func (f *fixture) checkout() {
	f.t.Helper()
	files := 0
	if err := f.turn.Checkout(f.t.Context(), func(_ context.Context, path string, data []byte) error {
		files++
		if path != "site.txt" || string(data) != "one" {
			f.t.Fatal("unexpected checkout")
		}
		return nil
	}); err != nil || files != 1 {
		f.t.Fatal("checkout failed", err)
	}
}

func TestCheckout(t *testing.T) {
	f := setup(t)
	f.checkout()
	if !slices.Equal(f.read, []string{"git/commits/" + commit, "git/trees/" + commit + "?recursive=1", "git/blobs/" + blob}) {
		t.Fatal("wrong checkout paths")
	}
	forbidden := func(context.Context, string, []byte) error { t.Fatal("unexpected upload"); return nil }
	if f.turn.Checkout(t.Context(), forbidden) == nil {
		t.Fatal("second checkout")
	}
	for _, bad := range []string{"redirect", "120000", "160000", ".git/config", "../other", "/root/key"} {
		t.Run(bad, func(t *testing.T) {
			f := setup(t)
			switch bad {
			case "redirect":
				f.redirected = true
			case "120000", "160000":
				f.mode = bad
			default:
				f.file = bad
			}
			uploaded := false
			err := f.turn.Checkout(t.Context(), func(context.Context, string, []byte) error { uploaded = true; return nil })
			if err == nil || uploaded || f.redirected && len(f.read) != 1 {
				t.Fatal("unsafe tree accepted")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f = setup(t)
	if f.turn.Checkout(ctx, func(context.Context, string, []byte) error { cancel(); return nil }) == nil {
		t.Fatal("expired during transfer")
	}
}
