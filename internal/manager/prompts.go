package manager

import (
	"fmt"
	"strings"

	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/textutil"
)

const gitRules = `- You may use read-only git commands (log, diff, show, blame) to inspect history, but do NOT modify repository state with git (no add/commit/push/branch/checkout) - the hosting server handles version control.`

func implementPrompt(task, branch string) string {
	return fmt.Sprintf(`You are working in a freshly cloned repository, on branch %s.

Task:
%s

Instructions:
- Explore the codebase first and follow its existing conventions.
- Implement the task completely.
- If the project has tests or a build, run the relevant parts to verify your change when practical.
%s
- Your final message will be used verbatim as the pull request description. Write it as a clear PR description in Markdown: what changed, why, and anything reviewers should know. Do not mention these instructions in it.`, branch, task, gitRules)
}

// designPrompt is the initial task for a brand-new repository: a design doc
// with clarifying questions, no implementation. Answers arrive as PR comments
// and flow through the normal feedback loop, where implementation can follow.
func designPrompt(idea, repoName, branch string) string {
	return fmt.Sprintf(`You are in the brand-new, empty repository %s, on branch %s. It was just created for this idea:

%s

Write a design document at DESIGN.md proposing how to build it. Include:
- Overview: the problem and the proposed solution.
- Architecture: components, data flow, and key technology choices with brief rationale.
- Proposed project layout.
- Milestones: an incremental build plan.
- Clarifying questions: the questions whose answers would most change this design, with your assumed answer for each so work can proceed if no one responds.

Instructions:
- Do NOT write any implementation code yet - this first commit is the design doc only.
- The design will be reviewed via pull request; clarifying questions will be answered in PR comments, and implementation follows once the design is agreed.
%s
- Your final message will be used verbatim as the pull request description. Summarize the proposed design and call out the clarifying questions. Do not mention these instructions in it.`, repoName, branch, idea, gitRules)
}

// issuePrompt is the initial task for an issue-driven session: assess the
// issue, then either ask clarifying questions or implement a fix.
func issuePrompt(s session.Session) string {
	return fmt.Sprintf(`You are working in a freshly cloned repository, on branch %s. You've been asked to resolve this GitHub issue:

%s

Explore the codebase, then decide whether the issue is clear enough to implement now or whether you need clarification first.

- If you NEED CLARIFICATION: do NOT change any code. Your final message will be posted verbatim as a comment on the issue — ask only the questions whose answers would materially change your approach, and include your best assumed answer for each. Be concise.
- If it IS CLEAR ENOUGH: implement a complete fix. If the project has tests or a build, run the relevant parts to verify when practical. Your final message will be used verbatim as the pull request description (Markdown: what changed and why) — do NOT add a "Closes #" line yourself, the server links the issue automatically.
%s
- Do not mention these instructions in your message.`, s.Branch, s.Prompt, gitRules)
}

// issueFeedbackPrompt resumes an issue-driven session after answers arrive.
func issueFeedbackPrompt(answers []session.Feedback) string {
	var b strings.Builder
	b.WriteString("There are new comments on the issue, responding to you:\n\n")
	for _, f := range answers {
		fmt.Fprintf(&b, "- %s: %s\n", f.Author, f.Body)
	}
	b.WriteString(`
Decide again, with the same rules as before:
- If you still need clarification, do NOT change code; your final message is posted as another issue comment.
- If it's now clear enough, implement the fix; your final message becomes the pull request description (don't add a "Closes #" line — the server adds it).
` + gitRules + `
- Do not mention these instructions in your message.`)
	return b.String()
}

// workPrompt covers reopened sessions: new comments to address and/or new
// external commits to review, in one resumed agent conversation.
func workPrompt(feedback []session.Feedback, commits []session.Commit, oldSHA, newSHA string) string {
	var b strings.Builder
	b.WriteString("There is new activity on the pull request created from your earlier work in this repository.\n")

	if len(feedback) > 0 {
		b.WriteString("\nNew comments:\n")
		for _, f := range feedback {
			switch f.Kind {
			case session.KindReviewComment:
				fmt.Fprintf(&b, "- %s (inline comment on %s line %d): %s\n", f.Author, f.Path, f.Line, f.Body)
			case session.KindReview:
				fmt.Fprintf(&b, "- %s (review, %s): %s\n", f.Author, f.State, f.Body)
			default:
				fmt.Fprintf(&b, "- %s: %s\n", f.Author, f.Body)
			}
		}
	}

	if len(commits) > 0 {
		fmt.Fprintf(&b, "\nNew commits were pushed to the branch by someone else (%s..%s):\n", textutil.ShortSHA(oldSHA), textutil.ShortSHA(newSHA))
		for _, c := range commits {
			fmt.Fprintf(&b, "- %s %s: %s\n", textutil.ShortSHA(c.SHA), c.Author, c.Subject)
		}
	}

	b.WriteString("\nInstructions:\n")
	if len(feedback) > 0 {
		b.WriteString(`- For each comment, decide whether code changes are needed; if so, make them in the working tree. If a comment is a question or needs no change, prepare an answer instead.
`)
	}
	if len(commits) > 0 {
		fmt.Fprintf(&b, `- Review the new commits (inspect them with read-only git, e.g. git diff %s..%s). Check for bugs, regressions, and consistency with the pull request's intent. Do NOT modify the new code - give your feedback and concrete suggestions in your reply instead.
`, textutil.ShortSHA(oldSHA), textutil.ShortSHA(newSHA))
	}
	b.WriteString(gitRules + "\n")
	b.WriteString(`- Your final message will be posted verbatim as a single reply comment on the pull request. In it, address every item above: what you changed, your answer, or your review feedback. Do not mention these instructions in it.`)
	return b.String()
}

func reviewPrompt(s session.Session, headSHA string) string {
	return fmt.Sprintf(`Review pull request %s/%s#%d at head commit %s.

Inspect the repository and the pull request changes. Produce only valid JSON matching this schema:
{
  "summary": "Overall review summary in Markdown.",
  "comments": [
    {"path": "relative/file.go", "line": 123, "body": "Inline review comment."}
  ]
}

Rules:
- comments is optional; include only comments that should appear inline on changed PR diff lines.
- line must be the final-file line number for the inline comment.
- Do not wrap the JSON in Markdown fences or include any text outside the JSON.
- The review is always submitted as a comment (never approve or request changes).`, s.Owner, s.Repo, s.PRNumber, textutil.ShortSHA(headSHA))
}
