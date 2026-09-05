package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/store"
)

// waitForIssueSession returns the session created for the given issue number,
// polling until it appears.
func waitForIssueSession(t *testing.T, st store.Store, issueNum int) session.Session {
	t.Helper()
	return waitSession(t, st, fmt.Sprintf("a session for issue #%d", issueNum),
		func(s session.Session) bool { return s.IssueNumber == issueNum })
}

func TestIssueAgentDirectiveSelectsAgentAndStripsDescription(t *testing.T) {
	fake := &fakeProvider{}
	m, _, _ := newTestManagerN(t, fake)
	m.agents = newAgentRegistry(t, &stubAgent{name: "claude"}, &stubAgent{name: "codex"}, &stubAgent{name: "grok"})

	for _, tt := range []struct {
		body          string
		wantAgent     string
		wantRemaining string
	}{
		{"codex implement caching", "codex", "implement caching"},
		{"  CLAUDE\n\nfix the race\nkeep this paragraph", "claude", "fix the race\nkeep this paragraph"},
		{"grok", "grok", ""},
		{"codexium implement caching", "", "codexium implement caching"},
		{"ordinary description", "", "ordinary description"},
	} {
		gotAgent, gotRemaining := m.issueAgentDirective(tt.body)
		if gotAgent != tt.wantAgent || gotRemaining != tt.wantRemaining {
			t.Errorf("issueAgentDirective(%q) = (%q, %q), want (%q, %q)",
				tt.body, gotAgent, gotRemaining, tt.wantAgent, tt.wantRemaining)
		}
	}

	s, claimed, err := m.createIssueSession(fake, session.Issue{
		Owner: "owner", Repo: "repo", Number: 42, Title: "Improve caching",
		Body: "CoDeX\n\nImplement an LRU cache.\n\nKeep metrics.",
	})
	if err != nil || !claimed {
		t.Fatalf("createIssueSession: claimed=%v err=%v", claimed, err)
	}
	if s.Agent != "codex" || s.AgentAutoSelected {
		t.Fatalf("agent selection = %q auto=%v, want pinned codex", s.Agent, s.AgentAutoSelected)
	}
	// The directive is stripped; the title stays, since it is usually where the
	// request itself is written.
	if want := "Improve caching\n\nImplement an LRU cache.\n\nKeep metrics."; s.Prompt != want {
		t.Fatalf("session prompt = %q, want %q", s.Prompt, want)
	}
}

func TestIssueWithoutDescriptionIsRejected(t *testing.T) {
	fake := &fakeProvider{}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	m.agents = newAgentRegistry(t, &stubAgent{name: "claude"}, &stubAgent{name: "codex"})
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 20, Title: "Empty", Body: "  \n\t"},
		{Owner: "owner", Repo: "repo", Number: 21, Title: "Directive only", Body: "CoDeX\n\n"},
	}

	m.PollOnce()

	if list, err := st.List(); err != nil {
		t.Fatal(err)
	} else if len(list) != 0 {
		t.Fatalf("empty descriptions should not create sessions; got %d", len(list))
	}
	if len(fake.posted) != 2 {
		t.Fatalf("expected one explanation per issue, got %v", fake.posted)
	}
	for _, comment := range fake.posted {
		if !strings.Contains(comment, "no description") ||
			!strings.Contains(comment, "reapply the `codey` label") ||
			!strings.Contains(comment, commentMarker) {
			t.Errorf("unexpected rejection comment: %q", comment)
		}
	}
	if len(fake.removedLabels) != 2 || fake.removedLabels[0] != "codey" || fake.removedLabels[1] != "codey" {
		t.Fatalf("expected the trigger label to be removed from both issues, got %v", fake.removedLabels)
	}
}

func TestIssueClarifyThenImplement(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 7, Title: "Add a --verbose flag", Body: "please add it", HTMLURL: "http://issue/7"},
	}

	// First turn: agent asks a clarifying question (no code changes).
	var firstPrompt string
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		firstPrompt = prompt
		return &agent.Result{SessionID: "cs-1", Result: "What should --verbose default to?"}, nil
	}
	m.PollOnce()
	s := waitForIssueSession(t, st, 7)
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	if s.Mode != session.ModeImplement {
		t.Fatalf("issue session mode = %q, want %q", s.Mode, session.ModeImplement)
	}
	if s.PRNumber != 0 {
		t.Fatalf("should not have a PR while clarifying: %+v", s)
	}
	if !strings.Contains(firstPrompt, "please add it") || !strings.Contains(firstPrompt, "Add a --verbose flag") || !strings.Contains(firstPrompt, "CLARIFICATION") {
		t.Fatalf("issue prompt wrong:\n%s", firstPrompt)
	}
	if !strings.Contains(firstPrompt, "branched from main") {
		t.Fatalf("issue prompt should name the base branch resolved by the clone:\n%s", firstPrompt)
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "What should --verbose default to?") {
		t.Fatalf("clarifying question not posted to issue: %v", fake.posted)
	}
	if !strings.Contains(fake.posted[0], commentMarker) {
		t.Fatal("issue comment should carry the codey marker")
	}
	if !strings.Contains(fake.posted[0], "Reply by `claude`") {
		t.Fatalf("issue comment should name the agent that made it: %q", fake.posted[0])
	}

	// Answer arrives; agent now implements.
	fake.issueComments = []session.Feedback{
		{Kind: "comment", Author: "alice", Body: "default to false", CreatedAt: time.Now().UTC().Add(time.Second)},
	}
	var resumeID, secondPrompt string
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		resumeID, secondPrompt = resume, prompt
		if err := os.WriteFile(filepath.Join(wd, "verbose.txt"), []byte("flag\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Added the --verbose flag."}, nil
	}
	pollAndWait(t, m)
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	if resumeID != "cs-1" {
		t.Fatalf("implement turn should resume the agent session, got %q", resumeID)
	}
	if !strings.Contains(secondPrompt, "default to false") {
		t.Fatalf("feedback prompt missing the answer:\n%s", secondPrompt)
	}
	if s.PRNumber == 0 {
		t.Fatal("expected a PR after the issue was clarified")
	}
	if len(fake.prBodies) != 1 || !strings.Contains(fake.prBodies[0], "Closes #7") {
		t.Fatalf("PR body must auto-link the issue with Closes #7: %v", fake.prBodies)
	}
	if !strings.Contains(fake.prBodies[0], "via `"+s.Agent+"`") {
		t.Fatalf("issue PR body should name the agent: %q", fake.prBodies[0])
	}
}

func TestIssueImplementsDirectlyAndDedups(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 9, Title: "Fix the typo", Body: "Correct the typo in the documentation.", HTMLURL: "http://issue/9"},
	}
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		if err := os.WriteFile(filepath.Join(wd, "fix.txt"), []byte("x\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-9", Result: "Fixed the typo."}, nil
	}

	m.PollOnce()
	s := waitForIssueSession(t, st, 9)
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	if want := "Fix the typo\n\nCorrect the typo in the documentation."; s.Prompt != want {
		t.Fatalf("issue task = %q, want the title followed by the description %q", s.Prompt, want)
	}
	// The issue's title titles the PR (and the commit) - not the first line of
	// its description, which is what a prompt built from the description alone
	// silently falls back to.
	if len(fake.prTitles) != 1 || fake.prTitles[0] != "Fix the typo" {
		t.Fatalf("PR title = %v, want the issue title", fake.prTitles)
	}
	if subject := gitOut(t, fake.bare, "log", "-1", "--format=%s", s.Branch); subject != "Fix the typo" {
		t.Fatalf("commit subject = %q, want the issue title", subject)
	}
	if len(fake.posted) != 0 {
		t.Fatalf("no issue comment expected when implementing directly: %v", fake.posted)
	}
	if s.PRNumber == 0 || len(fake.prBodies) != 1 || !strings.Contains(fake.prBodies[0], "Closes #9") {
		t.Fatalf("expected a PR linking the issue: pr=%d bodies=%v", s.PRNumber, fake.prBodies)
	}

	// Dedup: another poll must not create a second session for the same issue.
	m.PollOnce()
	list, _ := st.List()
	n := 0
	for _, x := range list {
		if x.IssueNumber == 9 {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("expected exactly one session for issue #9, got %d", n)
	}
}

func TestIssueOnEmptyRepoUsesNewRepoDesignFlow(t *testing.T) {
	bare := filepath.Join(t.TempDir(), "empty-origin.git")
	gitT(t, "", "init", "--bare", bare)
	fake := &fakeProvider{bare: bare}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 14, Title: "Build a task tracker",
			Body: "A small task tracker with a web UI.", HTMLURL: "http://issue/14"},
	}

	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		if err := os.WriteFile(filepath.Join(workdir, "DESIGN.md"), []byte("# Design\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-14", Result: "Proposed the task tracker design."}, nil
	}

	m.PollOnce()
	s := waitForIssueSession(t, st, 14)
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	if !s.NewRepo || s.BaseBranch != "main" {
		t.Fatalf("empty-repo issue was not promoted to new-repo flow: %+v", s)
	}
	if !strings.Contains(gotPrompt, "brand-new, empty repository owner/repo") ||
		!strings.Contains(gotPrompt, "DESIGN.md") ||
		!strings.Contains(gotPrompt, "A small task tracker with a web UI.") {
		t.Fatalf("empty-repo issue got the wrong prompt:\n%s", gotPrompt)
	}
	if s.PRNumber == 0 || len(fake.prBodies) != 1 || !strings.Contains(fake.prBodies[0], "Closes #14") {
		t.Fatalf("design PR must link the triggering issue: pr=%d bodies=%v", s.PRNumber, fake.prBodies)
	}
	if gitOut(t, bare, "rev-parse", "main") == "" {
		t.Fatal("main should exist after empty-repo issue bootstrap")
	}
	if files := gitOut(t, bare, "ls-tree", "--name-only", s.Branch); !strings.Contains(files, "DESIGN.md") {
		t.Fatalf("design branch should contain DESIGN.md, has: %s", files)
	}
}

func TestIssuePRClosedReleasesIssue(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 5, Title: "Do a thing", Body: "Implement the requested change.", HTMLURL: "http://issue/5"},
	}
	// Implement directly → PR opens.
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		_ = os.WriteFile(filepath.Join(wd, "f.txt"), []byte("x\n"), 0o644)
		return &agent.Result{SessionID: "cs-5", Result: "Done."}, nil
	}
	m.PollOnce()
	s := waitForIssueSession(t, st, 5)
	s = waitStatus(t, st, s.ID, session.StatusWatching)
	if s.PRNumber == 0 {
		t.Fatal("expected a PR")
	}
	postedBefore := len(fake.posted)

	// The PR is closed without merging.
	fake.state = hosting.PRClosed
	m.PollOnce()
	waitStatus(t, st, s.ID, session.StatusClosed)

	// codey posted a release comment on the issue and removed the label.
	if len(fake.posted) != postedBefore+1 || !strings.Contains(fake.posted[len(fake.posted)-1], "closed without merging") {
		t.Fatalf("expected a release comment on the issue, posted=%v", fake.posted)
	}
	if len(fake.removedLabels) != 1 || fake.removedLabels[0] != "codey" {
		t.Fatalf("expected the codey label to be removed, got %v", fake.removedLabels)
	}
	if !slices.Equal(fake.deletedBranches, []string{s.Branch}) {
		t.Fatalf("deleted branches = %v, want [%s]", fake.deletedBranches, s.Branch)
	}
}

func TestCloseSessionReleasesIssue(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 7, Title: "Do a thing", Body: "Implement the requested change.", HTMLURL: "http://issue/7"},
	}
	// Implement directly → PR opens.
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		_ = os.WriteFile(filepath.Join(wd, "f.txt"), []byte("x\n"), 0o644)
		return &agent.Result{SessionID: "cs-7", Result: "Done."}, nil
	}
	m.PollOnce()
	s := waitForIssueSession(t, st, 7)
	s = waitStatus(t, st, s.ID, session.StatusWatching)
	if s.PRNumber == 0 {
		t.Fatal("expected a PR")
	}
	postedBefore := len(fake.posted)

	// Manually close the session via the UI's close button.
	if err := m.CloseSession(s.ID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	waitStatus(t, st, s.ID, session.StatusClosed)

	// The issue is released: a note is posted and the label removed. The PR is
	// left untouched — we only stop watching it.
	if len(fake.posted) != postedBefore+1 || !strings.Contains(fake.posted[len(fake.posted)-1], "session for this issue was closed") {
		t.Fatalf("expected a release comment on the issue, posted=%v", fake.posted)
	}
	if len(fake.removedLabels) != 1 || fake.removedLabels[0] != "codey" {
		t.Fatalf("expected the codey label to be removed, got %v", fake.removedLabels)
	}
	if len(fake.deletedBranches) != 0 {
		t.Fatalf("manual session closure must leave an open PR branch intact, deleted=%v", fake.deletedBranches)
	}
}

func TestPollIssuesStripsLabelFromFinishedIssue(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"

	// A finished (closed) session already exists for issue #3, but the issue
	// is still labeled (an earlier label removal didn't take).
	if err := st.Put(session.Session{
		ID: "old", Provider: "fake", Owner: "owner", Repo: "repo",
		IssueNumber: 3, Status: session.StatusClosed, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	fake.searchIssues = []session.Issue{{Owner: "owner", Repo: "repo", Number: 3, Title: "x"}}

	m.PollOnce()

	if len(fake.removedLabels) != 1 || fake.removedLabels[0] != "codey" {
		t.Fatalf("expected the stale label to be removed, got %v", fake.removedLabels)
	}
	list, _ := st.List()
	n := 0
	for _, s := range list {
		if s.IssueNumber == 3 {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("must not create a new session for an issue that already has one; got %d", n)
	}
}

func TestIssueWatchingDisabledWhenNoLabel(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake) // IssueLabel unset → disabled
	fake.searchIssues = []session.Issue{{Owner: "owner", Repo: "repo", Number: 1, Title: "x"}}
	m.PollOnce()
	if list, _ := st.List(); len(list) != 0 {
		t.Fatalf("issue watching should be off with no label; got %d sessions", len(list))
	}
}

func TestIssueCommentsDuringInitialTurnAreNotSkipped(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 9, Title: "Add caching", Body: "cache the results", HTMLURL: "http://issue/9"},
	}
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		return &agent.Result{SessionID: "cs-1", Result: "Which cache backend should I use?"}, nil
	}
	m.PollOnce()
	s := waitForIssueSession(t, st, 9)
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	// A comment posted while the agent was running (after the session's
	// creation-time cursor but before the turn finished) must still be seen:
	// the clarification turn advances the cursor only past comments it handled.
	fake.issueComments = []session.Feedback{
		{Kind: "comment", Author: "alice", Body: "use redis", CreatedAt: s.CreatedAt.Add(time.Millisecond)},
	}
	var secondPrompt string
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		secondPrompt = prompt
		return &agent.Result{SessionID: "cs-1", Result: "Any preference on TTLs?"}, nil
	}
	pollAndWait(t, m)
	waitStatus(t, st, s.ID, session.StatusWatching)

	if !strings.Contains(secondPrompt, "use redis") {
		t.Fatalf("mid-run issue comment was skipped; second prompt:\n%s", secondPrompt)
	}
	if len(fake.posted) != 2 || !strings.Contains(fake.posted[1], "Any preference on TTLs?") {
		t.Fatalf("second clarification not posted: %v", fake.posted)
	}
}

// The issue's title is usually where the request lives, so it belongs in the
// task the agent is given (and, through it, in the commit and PR title).
func TestIssueTask(t *testing.T) {
	for _, tt := range []struct {
		name, title, description, want string
	}{
		{"title and description", "Crash on empty config", "It panics.", "Crash on empty config\n\nIt panics."},
		{"description only", "", "It panics.", "It panics."},
		{"title only", "Crash on empty config", "", "Crash on empty config"},
		{"surrounding whitespace", "  Crash  \n", "\n It panics. ", "Crash\n\nIt panics."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := issueTask(tt.title, tt.description); got != tt.want {
				t.Fatalf("issueTask(%q, %q) = %q, want %q", tt.title, tt.description, got, tt.want)
			}
		})
	}
}

// The commit and PR title come off the front of the task, which is why
// issueTask puts the issue's title there.
func TestIssueChangeTitle(t *testing.T) {
	s := session.Session{IssueNumber: 7, Prompt: issueTask("Crash on empty config", "It panics.")}
	if got := issueChangeTitle(s); got != "Crash on empty config" {
		t.Fatalf("issueChangeTitle = %q, want the issue title", got)
	}

	// An issue with no title falls back to its description rather than to the
	// blank title a bare title+"\n\n"+body concatenation would produce.
	s.Prompt = issueTask("", "It panics.")
	if got := issueChangeTitle(s); got != "It panics." {
		t.Fatalf("issueChangeTitle = %q, want the description", got)
	}

	// Nothing to derive from at all still names the issue it is addressing.
	s.Prompt = ""
	if got := issueChangeTitle(s); got != "Address issue #7" {
		t.Fatalf("issueChangeTitle = %q, want the issue-number fallback", got)
	}
}

// TestIssueDirectiveFallsBackWhenAgentUnavailable: a directive naming an agent
// whose CLI isn't on this host is treated like an unusable review-trigger
// name — the session is created anyway, on an automatically selected agent,
// with the directive still stripped from the prompt. Without the fallback the
// session would be pinned to an agent that fails its first turn.
func TestIssueDirectiveFallsBackWhenAgentUnavailable(t *testing.T) {
	fake := &fakeProvider{}
	m, _, _ := newTestManagerN(t, fake)
	m.agents = newAgentRegistry(t, &stubAgent{name: "claude"}, &stubAgent{name: "codex", unavailable: true})

	s, claimed, err := m.createIssueSession(fake, session.Issue{
		Owner: "owner", Repo: "repo", Number: 43, Title: "Improve caching",
		Body: "codex\n\nImplement an LRU cache.",
	})
	if err != nil || !claimed {
		t.Fatalf("createIssueSession: claimed=%v err=%v", claimed, err)
	}
	if s.Agent != "claude" || !s.AgentAutoSelected {
		t.Fatalf("agent selection = %q auto=%v, want automatic claude", s.Agent, s.AgentAutoSelected)
	}
	if want := "Improve caching\n\nImplement an LRU cache."; s.Prompt != want {
		t.Fatalf("session prompt = %q, want %q", s.Prompt, want)
	}
}
