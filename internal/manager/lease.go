package manager

import (
	"context"
	"fmt"
	"strings"

	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

// mergeAndRepush preserves both the new default-branch ancestry and commits
// pushed concurrently to the PR. Rebasing the rewritten branch back onto the
// old PR history would replay the default branch itself. Instead merge the
// new remote head, checkpointing the exact target before modifying Git state.
func (m *Manager) mergeAndRepush(ctx context.Context, prov hosting.Provider, s session.Session, pending *session.PendingDelivery, pushErr error) error {
	for {
		rejection := gitops.RedactToken(pushErr.Error())
		if pending.RebaseRounds >= maxRebaseRounds {
			return m.giveUpRebase(ctx, s, rejection, fmt.Sprintf("the branch moved again after %d integration rounds", pending.RebaseRounds))
		}
		if err := m.fetch(ctx, prov, s); err != nil {
			return err
		}
		remote, err := gitops.RefSHA(ctx, s.Workspace, "origin/"+s.Branch)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return m.giveUpRebase(ctx, s, rejection, "remote branch is missing after fetch; refusing to recreate it")
		}
		local, err := gitops.HeadSHA(ctx, s.Workspace)
		if err != nil {
			return err
		}
		if remote == local {
			// The earlier push succeeded but its acknowledgement was lost.
			return nil
		}
		advanced, err := gitops.IsAncestor(ctx, s.Workspace, pending.LeaseSHA, remote)
		if err != nil || !advanced || remote == pending.LeaseSHA {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return m.giveUpRebase(ctx, s, rejection, "remote history was rewritten or did not advance; refusing to overwrite it")
		}
		pending.RebaseRounds++
		pending.ConflictTurns = 0
		pending.MergeHeadSHA = remote
		if err := m.saveRebaseState(s.ID, pending, nil); err != nil {
			return err
		}
		if err := m.integrateLeaseHead(ctx, s, pending); err != nil {
			return err
		}
		pushErr = m.pushWithRetry(ctx, prov, s)
		if pushErr == nil || !gitops.IsNonFastForward(pushErr) {
			return pushErr
		}
	}
}

func (m *Manager) integrateLeaseHead(ctx context.Context, s session.Session, pending *session.PendingDelivery) error {
	if gitops.MergeInProgress(ctx, s.Workspace) {
		return m.scheduleConflictTurn(ctx, s, pending)
	}
	if err := gitops.ConnectRebasedHistory(ctx, s.Workspace, pending.LeaseSHA); err != nil {
		return err
	}
	conflicted, err := gitops.Merge(ctx, s.Workspace, pending.MergeHeadSHA)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return m.giveUpRebase(ctx, s, nonFastForwardRejection, "merge of concurrent changes failed: "+err.Error())
	}
	if conflicted {
		return m.scheduleConflictTurn(ctx, s, pending)
	}
	return m.finishRebase(ctx, s, pending)
}

func leaseConflictPrompt(s session.Session, files []string, again bool) string {
	prompt := fmt.Sprintf(`The force-with-lease push was rejected because someone pushed to branch %s while you were working. Merging their commits into your rebased branch stopped with merge conflicts in:
- %s

Resolve the conflicted files, preserving both changes where applicable and removing all conflict markers. The workspace is mid-merge. Use read-only git to inspect the incoming commits and handle deleted or renamed files as needed.
Do NOT run git add, git commit, git merge --continue, git merge --abort, or other commands that modify Git state. The server stages your files, finishes the merge, and retries the push with an updated explicit lease.
Your final message will be appended to the pending PR reply. Briefly explain what conflicted and how you resolved it.
`, s.Branch, strings.Join(files, "\n- "))
	if again {
		prompt += "Your previous resolution left conflicts unresolved. Remove the remaining conflict markers.\n"
	}
	return prompt + outputStyle
}

func withIntegrationNote(body, note string) string {
	return withResolutionNote(body, note, "**Merged concurrent changes** into the rebased branch, resolving conflicts:")
}
