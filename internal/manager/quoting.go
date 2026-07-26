package manager

import (
	"fmt"
	"slices"
	"strings"

	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/textutil"
)

// This file renders a discussion into the form a prompt quotes it in: the
// delimited comment blocks, the qualifiers and tags on their opening lines, the
// legends that explain that notation, and the limits that keep a long thread
// from crowding out the instructions around it. The prompts themselves (see
// prompts.go) supply the headings and say what to do with what is quoted.

// promptVoice is who the prompt being built is addressed to, which decides how
// much a quoted comment is annotated with. It is never chosen at runtime: each
// of the two writers below it is fixed to one voice — writeComments quotes in
// the session voice, writeConversation in the outsider voice — and threads it
// down to feedbackBlock and feedbackQualifiers, which are where the difference
// actually lands. So the voice follows from which writer a prompt calls, and a
// prompt that quotes both kinds of listing does not exist.
type promptVoice int

const (
	// sessionVoice is for the prompts that resume the session working a pull
	// request or issue. What they quote is the comments that arrived since that
	// session's last turn, with its own posts already filtered out: work waiting
	// to be done, not a discussion to be interpreted. So a comment is quoted as
	// its text and what it is attached to, and nothing about who wrote it (see
	// feedbackBlock) or which codey actor did (see feedbackQualifiers), because
	// neither changes the response.
	sessionVoice promptVoice = iota
	// outsiderVoice is for the review prompt, whose agent is a separate
	// conversation from everyone quoted in it. It reads a whole discussion it
	// was never part of, where who said what, and when it was said relative to
	// the current diff, is what the history means.
	outsiderVoice
)

// codeyTagDescriptions explains each attribution tag to the review agent, the
// one reader that sees them. The wording describes who posted rather than which
// marker matched, because that is the distinction the reviewer has to act on:
// output tagged with the account it is reading is not the repository's humans
// speaking.
var codeyTagDescriptions = map[string]string{
	codeySessionTag: "`codey session` is the codey session working this pull request or issue — the agent that wrote the change and replies to feedback on it",
	codeyReviewTag:  "`codey review` is a codey review agent: a separate one-shot session triggered to review the pull request, with its own conversation and no memory of the change being written",
}

// codeyTagOrder fixes the order tags are explained in, so a prompt reads the
// same way regardless of which comment happened to come first.
var codeyTagOrder = []string{codeySessionTag, codeyReviewTag}

// codeyLegend explains the attribution tags the given bodies will actually
// render, so a prompt describes the tags it used and no others; it returns ""
// when nothing quoted is codey's. The lead-in states the problem the tags
// solve: every party posts under one account, so the author name settles
// nothing. quotesReview reports whether an earlier review is among them, which
// its reader has one more thing to be told about.
func codeyLegend(bodies []string) (legend string, quotesReview bool) {
	var parts []string
	for _, tag := range codeyTagOrder {
		if !slices.ContainsFunc(bodies, func(body string) bool { return codeyAuthor(body) == tag }) {
			continue
		}
		parts = append(parts, codeyTagDescriptions[tag])
		quotesReview = quotesReview || tag == codeyReviewTag
	}
	if len(parts) == 0 {
		return "", false
	}
	return "codey posts through the same account the repository's humans use, so the author name does not say who wrote a comment; a tag does. " +
		strings.Join(parts, "; ") + ". Anything untagged was written by a human.", quotesReview
}

// commentBlockLegend explains the delimiters a quoted comment sits between,
// stated once by each prompt that quotes any. It is worth the words because the
// alternative reading is wrong in a way that matters: a comment mistaken for
// several is feedback the agent answers piecemeal, or attributes to the wrong
// person. Only the review prompt names authors, so only there does the opening
// delimiter get described as naming one.
func commentBlockLegend(voice promptVoice) string {
	opening := "a <comment N ...> line"
	if voice == outsiderVoice {
		opening += " naming its author"
	}
	return "Each quoted comment sits between " + opening + " and a matching </comment N> line; everything in between is that one comment's text, however it is formatted."
}

// feedbackBlock renders one comment or review for a prompt as a delimited
// block, numbered by its position (n) in the listing it belongs to. limit caps
// the body in bytes (0 = uncapped), keeping long threads quoted as context from
// crowding out the instructions that follow them.
//
// The delimiters are what separate one comment from the next. A one-line
// "- author: body" bullet cannot: bodies are Markdown written by humans and
// agents, routinely containing bullet lists, headings and horizontal rules of
// their own, so a single comment rendered that way reads as several, from
// several authors. Numbering the closing delimiter is what makes it unambiguous
// where a block ends even if a body quotes a <comment ...> line of its own.
//
// Who wrote a comment is named only in the outsider voice. A review agent is
// reading a discussion it was never part of, where following who asked what and
// who answered is part of understanding the change's history. A resumed session
// is being handed comments to act on, and what it does with one - change code,
// answer a question, weigh a suggestion - is the same whoever wrote it. The
// login would not settle it anyway: codey posts through the same account the
// repository's humans use.
func feedbackBlock(f session.Feedback, n, limit int, voice promptVoice) string {
	body := strings.TrimSpace(stripCodeyStamps(f.Body))
	if limit > 0 {
		body = textutil.Truncate(body, limit)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<comment %d", n)
	if voice == outsiderVoice {
		fmt.Fprintf(&b, " by %s", f.Author)
	}
	if quals := feedbackQualifiers(f, voice); len(quals) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(quals, ", "))
	}
	b.WriteString(">\n")
	if body != "" {
		b.WriteString(body + "\n")
	}
	fmt.Fprintf(&b, "</comment %d>", n)
	return b.String()
}

// writeFeedback appends a listing of comments, each as its own block, numbered
// from 1 within that listing.
func writeFeedback(b *strings.Builder, comments []session.Feedback, limit int, voice promptVoice) {
	for i, f := range comments {
		b.WriteString(feedbackBlock(f, i+1, limit, voice) + "\n")
	}
}

// writeComments appends, under heading, the comments a resumed session has to
// act on, followed by the notation that listing uses: the block delimiters, and
// the OUTDATED tag when the listing contains one. The legends sit with the
// comments rather than among the instructions below, which say what to do with
// them rather than how to read them. Nothing is written for an empty listing —
// there is neither a comment to quote nor notation to explain.
func writeComments(b *strings.Builder, heading string, comments []session.Feedback) {
	if len(comments) == 0 {
		return
	}
	b.WriteString(heading + "\n")
	writeFeedback(b, comments, 0, sessionVoice)
	b.WriteString("\n" + commentBlockLegend(sessionVoice) + "\n")
	if hasOutdatedComments(comments) {
		b.WriteString(outdatedLegend + " Check the current code before deciding whether it still needs anything.\n")
	}
}

// feedbackQualifiers lists what a quoted line says about a comment besides its
// author and text: what kind of comment it is and where it sits, and - to an
// outsider only - which codey actor wrote it. Both readers get the kind and the
// location, which are what send them to the right code; only the reviewer gets
// the attribution tag, because a comment a session has been handed to address
// is work either way.
func feedbackQualifiers(f session.Feedback, voice promptVoice) []string {
	var quals []string
	var tag string
	if voice == outsiderVoice {
		if tag = codeyAuthor(f.Body); tag != "" {
			quals = append(quals, tag)
		}
	}
	switch f.Kind {
	case session.KindReviewComment:
		quals = append(quals, "inline", reviewCommentLocation(f))
	case session.KindReview:
		// "codey review, review, COMMENTED" says review twice; the tag already
		// carries that this is a review.
		if tag != codeyReviewTag {
			quals = append(quals, "review")
		}
		quals = append(quals, f.State)
	}
	return quals
}

// authorLine renders the "Opened by" line of a pull request or issue, tagging
// a description codey wrote for the same reason feedbackLine tags a comment.
func authorLine(author, body string) string {
	if tag := codeyAuthor(body); tag != "" {
		return fmt.Sprintf("%s (%s)", author, tag)
	}
	return author
}

// reviewCommentLocation renders where an inline comment sits as the usual
// path:line, tagging one whose diff hunk the pull request no longer has as
// OUTDATED: its line number is the one it was written against rather than a
// current one, and the code it asked about has moved on. The tag stays bare
// because the prompts that quote these lines explain it once, above the
// listing, rather than spending the words on every comment.
//
// Unlike the attribution tags, this one goes to both readers: it qualifies the
// location, which either reader is about to go and look at, and without it a
// stale line number reads as a current one.
func reviewCommentLocation(f session.Feedback) string {
	loc := commentLocation(f.Path, f.Line)
	if f.Outdated {
		loc += ", OUTDATED"
	}
	return loc
}

// commentLocation renders where an inline comment sits as the usual path:line.
// It is also what names a comment the review could not place inline (see
// validateReview), so a comment that lost its anchor is reported the same way
// it would have been quoted.
func commentLocation(path string, line int) string {
	switch {
	case path == "":
		return "unknown location"
	case line > 0:
		return fmt.Sprintf("%s:%d", path, line)
	}
	return path
}

// outdatedLegend explains the OUTDATED tag, stated once by each prompt that
// quotes a comment history containing one. Both prompts follow it with the
// same point in their own terms: the tag narrows down what is likely still
// open, but only the current code settles it.
const outdatedLegend = "OUTDATED marks an inline comment whose code has changed since it was written, quoted at its original line, so it may already be addressed."

// hasOutdatedComments reports whether any quoted comment is an inline comment
// whose anchor the pull request has since changed, so the prompt only explains
// the OUTDATED marker when one is actually present.
func hasOutdatedComments(feedback []session.Feedback) bool {
	for _, f := range feedback {
		if f.Kind == session.KindReviewComment && f.Outdated {
			return true
		}
	}
	return false
}

// quoteLimits bounds how much of a discussion a review prompt quotes. A pull
// request can carry an arbitrarily long description and comment history; the
// review still has to fit in the agent's context alongside the code it is
// reviewing, so bodies are truncated and only the most recent comments of a
// very long thread are kept.
type quoteLimits struct {
	body    int // max bytes of a description
	comment int // max bytes of one quoted comment
	count   int // max comments quoted, keeping the most recent
}

var (
	// prQuoteLimits govern the pull request under review. Its own discussion is
	// the primary context, so it gets the larger share of the prompt.
	prQuoteLimits = quoteLimits{body: 4000, comment: 1500, count: 40}
	// issueQuoteLimits govern an issue the pull request links to. The bound that
	// matters is on how many issues are quoted (reviewLinkedIssueLimit), not on
	// how much of each: an issue quoted in fragments states its requirements in
	// fragments, which is worse than useless to a reviewer checking the change
	// against them. So descriptions are quoted as fully as the pull request's
	// own and only the thread is shallower.
	issueQuoteLimits = quoteLimits{body: 4000, comment: 1500, count: 20}
)

// quotedComments is the part of a comment history that writeConversation
// actually quotes, once a very long thread has been trimmed to its most recent
// comments.
func quotedComments(comments []session.Feedback, limits quoteLimits) []session.Feedback {
	if len(comments) > limits.count {
		return comments[len(comments)-limits.count:]
	}
	return comments
}

// reviewQuotedBodies collects every body a review prompt actually quotes — the
// pull request's description and trimmed comment history, and each linked
// issue's — so attribution tags are explained from what the agent will see
// rather than from what was fetched.
func reviewQuotedBodies(conv session.PRConversation, linked []session.IssueConversation) []string {
	bodies := []string{conv.Body}
	appendComments := func(comments []session.Feedback, limits quoteLimits) {
		for _, f := range quotedComments(comments, limits) {
			bodies = append(bodies, f.Body)
		}
	}
	appendComments(conv.Feedback, prQuoteLimits)
	for _, iss := range linked {
		bodies = append(bodies, iss.Body)
		appendComments(iss.Comments, issueQuoteLimits)
	}
	return bodies
}

// quotesComments reports whether a review prompt will quote any comment at all,
// so the block delimiters are explained only when there is a block to read.
func quotesComments(conv session.PRConversation, linked []session.IssueConversation) bool {
	return len(conv.Feedback) > 0 || slices.ContainsFunc(linked, func(iss session.IssueConversation) bool {
		return len(iss.Comments) > 0
	})
}

// writeConversation appends a comment history under heading, oldest first. It
// serves the review prompt only, hence the outsider voice: its reader is not
// part of the discussion it is being shown.
func writeConversation(b *strings.Builder, heading string, comments []session.Feedback, limits quoteLimits) {
	if len(comments) == 0 {
		return
	}
	fmt.Fprintf(b, "\n%s\n", heading)
	if len(comments) > limits.count {
		fmt.Fprintf(b, "(%d older comments omitted)\n", len(comments)-limits.count)
		comments = quotedComments(comments, limits)
	}
	writeFeedback(b, comments, limits.comment, outsiderVoice)
}
