package manager

import (
	"context"
	"log"
	"os"
	"path/filepath"

	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

// Workspace and git mechanics shared by every kind of turn: clones, the
// token-free remote an agent sees, committing what it left behind, and
// pushing.

// push refreshes the remote URL (in case the provider token rotated) and pushes.
func (m *Manager) push(ctx context.Context, prov hosting.Provider, s session.Session) error {
	if err := gitops.SetRemote(ctx, s.Workspace, prov.CloneURL(s.Owner, s.Repo)); err != nil {
		return err
	}
	if s.PendingDelivery != nil && s.PendingDelivery.LeaseSHA != "" {
		return gitops.PushWithLease(ctx, s.Workspace, s.Branch, s.PendingDelivery.LeaseSHA)
	}
	return gitops.Push(ctx, s.Workspace, s.Branch)
}

// stripRemoteToken swaps the workspace's tokenized remote for the plain clone
// URL before an agent turn. The agent runs unsandboxed on untrusted input (PR
// comments, issue bodies), so the token must not sit in .git/config where a
// prompt-injected instruction could read it. The full branch history is
// already local, and push re-embeds the token when it's needed.
func stripRemoteToken(ctx context.Context, prov hosting.Provider, s session.Session) error {
	return gitops.SetRemote(ctx, s.Workspace, prov.PlainCloneURL(s.Owner, s.Repo))
}

// clearWorkspace removes any leftover clone and ensures the workspaces parent
// directory exists, so the next clone starts fresh (which also makes restart
// recovery idempotent).
func clearWorkspace(s session.Session) error {
	if err := os.RemoveAll(s.Workspace); err != nil {
		return err
	}
	return os.MkdirAll(filepath.Dir(s.Workspace), 0o755)
}

// freshWorkspace resets the session's workspace to a fresh clone of branch
// ("" = the provider's default branch).
func freshWorkspace(ctx context.Context, prov hosting.Provider, s session.Session, branch string) error {
	if err := clearWorkspace(s); err != nil {
		return err
	}
	return gitops.Clone(ctx, prov.CloneURL(s.Owner, s.Repo), s.Workspace, branch)
}

// commitIfDirty stages and commits any uncommitted workspace changes, then
// returns how many commits HEAD is ahead of baseRef. Shared by the initial
// implement path, issue turns, and PR work units. AheadCount errors are
// returned (not swallowed): callers must not push/reply/advance cursors when
// they cannot tell whether local commits need publishing. For work units that
// previously ignored AheadCount failures, this is an intentional behavior
// alignment with the initial/issue paths — a persistent failure retries until
// MaxConsecutiveErrors rather than limping with an unpushed commit.
func commitIfDirty(ctx context.Context, workdir, message, baseRef string) (ahead int, err error) {
	changed, err := gitops.HasChanges(ctx, workdir)
	if err != nil {
		return 0, err
	}
	if changed {
		if err := gitops.CommitAll(ctx, workdir, message); err != nil {
			return 0, err
		}
	}
	return gitops.AheadCount(ctx, workdir, baseRef)
}

// releaseWorkspace deletes the clone; it is recreated on demand for the next
// work unit. Agent conversation storage is keyed to the workspace path (not
// its contents), so resuming still works after re-cloning.
func (m *Manager) releaseWorkspace(s session.Session) {
	if err := os.RemoveAll(s.Workspace); err != nil {
		log.Printf("session %s: failed to remove workspace: %v", s.ID, err)
	}
}
