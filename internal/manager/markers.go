package manager

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/pliu/codey/internal/session"
)

// This file owns codey's stamps: the hidden markers and visible footers it
// signs its posts with, and the two things that read them back — filtering
// codey's own comments out of the activity it polls for, and stripping the
// bookkeeping out of a body before it is quoted into a prompt.
//
// The two readers pull in opposite directions, which is why stripping happens
// at prompt-build time rather than at fetch time: withoutCodeyComments and
// ReviewWithMarkerExists both match on the raw bodies and must keep seeing the
// markers.

// commentMarker tags every comment/PR body codey posts, so the poller can
// ignore its own output even if author matching fails.
const commentMarker = "<!-- codey -->"

// reviewMarker tags a one-shot review and its inline comments with the session
// that produced them. It deliberately does not contain commentMarker: a review
// posted on a codey-managed PR is meant to be picked up by that PR's implement
// session as feedback to address, not filtered out as codey's own output.
func reviewMarker(s session.Session) string {
	return fmt.Sprintf("<!-- codey review session: %s trigger_comment: %d -->", s.ID, s.ReviewTriggerCommentID)
}

// agentReplyBody formats an agent-authored issue or PR conversation reply.
// Naming the agent in the visible footer makes the author clear when sessions
// are distributed across multiple providers. The marker remains in every
// reply so the poller can filter codey's own comments.
func (m *Manager) agentReplyBody(s session.Session, body string) string {
	return fmt.Sprintf("%s\n\n%s\n_Reply by `%s`._", body, commentMarker, m.agentName(s))
}

// agentPRBody formats the pull request description from the agent's final
// message. Like agentReplyBody, it names the agent so the PR conversation
// (whose first post is the description) shows who implemented the change.
func (m *Manager) agentPRBody(s session.Session, body, footer string) string {
	return fmt.Sprintf("%s\n\n%s\n_%s via `%s`._", body, commentMarker, footer, m.agentName(s))
}

// agentReviewBody formats the conversation-level summary of a one-shot pull
// request review. The visible footer identifies which agent performed the
// review, while the hidden marker preserves restart-safe deduplication.
func (m *Manager) agentReviewBody(s session.Session, body string) string {
	return fmt.Sprintf("%s\n\n%s\n_Review by `%s`._", strings.TrimSpace(body), reviewMarker(s), m.agentName(s))
}

// agentReviewCommentBody stamps one inline comment of a review with the same
// session marker its summary carries, so a session that later quotes the
// comment can attribute it to codey rather than to the human whose account it
// was posted under. It carries no visible footer: the comments hang off a
// review whose summary already names the agent, and repeating that on every
// line would bury the review itself.
func (m *Manager) agentReviewCommentBody(s session.Session, body string) string {
	return fmt.Sprintf("%s\n\n%s", strings.TrimSpace(body), reviewMarker(s))
}

// withoutCodeyComments drops feedback that carries codey's own marker so the
// poller never treats its replies as user activity.
func withoutCodeyComments(all []session.Feedback) []session.Feedback {
	var out []session.Feedback
	for _, f := range all {
		if strings.Contains(f.Body, commentMarker) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// codeyMarkerPattern matches the hidden HTML comments codey stamps into the
// bodies it posts: commentMarker and the per-session reviewMarker. They exist
// for codey's own bookkeeping — the poller filters its replies by
// commentMarker, and startup recovery finds an already-posted review by
// reviewMarker — and mean nothing to an agent reading the discussion.
const codeyMarkerPattern = `(?s)<!--\s*codey\b.*?-->`

// codeyMarkerRe matches a marker on its own, which is what tells codeyAuthor
// that a body is codey's.
var codeyMarkerRe = regexp.MustCompile(codeyMarkerPattern)

// codeyReviewMarkerRe matches the per-session marker that a review and its
// inline comments carry, distinguishing a one-shot review session's output from
// the PR/issue session's own comments.
var codeyReviewMarkerRe = regexp.MustCompile(`(?s)<!--\s*codey review session:.*?-->`)

// codeyStampRe matches a marker together with the visible attribution footer
// that trails it — `_Reply by `claude`._`, `_Review by `claude`._`, `_Opened by
// codey session `abc` via `codex`._`. Every body codey posts ends with the
// marker followed, except on a review's inline comments, by that one italic
// line, so the footer is matched by its position after the marker rather than
// by its wording, which keeps this working as the footers are reworded. It must
// be the whole line, italics to line end, so that prose which merely happens to
// follow a marker is left alone.
var codeyStampRe = regexp.MustCompile(codeyMarkerPattern + `(?:[ \t]*\r?\n_[^\n]*_[ \t]*\r?(?:\n|$))?`)

// blankRunRe matches the run of blank lines a stripped stamp leaves behind,
// which collapses back to a single paragraph break.
var blankRunRe = regexp.MustCompile(`\n{3,}`)

// stripCodeyStamps removes codey's hidden markers and the attribution footers
// they precede from a body, so quoted text reads as the prose that was actually
// written. The footer goes for the same reason as the marker: it is codey's
// bookkeeping, not part of what its agent wrote. Where who posted does matter —
// the review prompt — the tag on the quoted line says it, and says it more
// usefully, since the tag distinguishes a session from a review while the
// footer only names the CLI behind it.
func stripCodeyStamps(body string) string {
	if !strings.Contains(body, "<!--") {
		return body
	}
	return blankRunRe.ReplaceAllString(codeyStampRe.ReplaceAllString(body, ""), "\n\n")
}

// The tags that replace, in the review prompt, the hidden marker a quoted body
// loses to stripCodeyStamps. Three parties post under one host account, and
// only the marker tells them apart: the repository's humans (untagged), the
// session working the pull request or issue, and a one-shot review session.
// Each tag stays bare, like the OUTDATED tag, and is explained once above the
// listing (see codeyLegend).
const (
	codeySessionTag = "codey session"
	codeyReviewTag  = "codey review"
)

// codeyAuthor identifies which codey actor posted a body, returning "" for one
// codey did not post. commentMarker is checked first because it appears in
// everything a PR/issue session posts and is deliberately absent from reviews,
// so it is the more reliable of the two signals.
func codeyAuthor(body string) string {
	if !strings.Contains(body, "<!--") {
		return ""
	}
	switch {
	case strings.Contains(body, commentMarker):
		return codeySessionTag
	case codeyReviewMarkerRe.MatchString(body):
		return codeyReviewTag
	case codeyMarkerRe.MatchString(body):
		// Marker-shaped but not one of the two known forms (an older or newer
		// marker): still codey's, and the session is the safer attribution.
		return codeySessionTag
	}
	return ""
}
