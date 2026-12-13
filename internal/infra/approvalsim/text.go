// Package approvalsim is the stand-in hosts' approvals (#3416) — the fixture,
// the in-memory host and the gateway double share it, as they share logsim: the
// platform's rules (one pending approval per conversation, a grant claimed
// once) in one Book, and the platform's sentences, so a plugin scripted against
// any of them meets what the platform would do and relays what it would say.
//
// 🔴 The sentences are copies, never a source: the conversations API writes every one of these,
// and the real host relays the platform's own. Each is held equal to the
// platform's text by a pin in the platform's repository; edit the platform's
// first, then mirror it here. None names a harness, a member or the command.
package approvalsim

import (
	"strings"
	"unicode/utf8"
)

// NeedsApproval is the open's sentence for an approval a manager must give.
const NeedsApproval = "A person who manages agents must approve this command before it runs outside your sandbox, " +
	"and they have been asked. Tell the person you are writing to that you are waiting for that approval and end " +
	"your turn; you will be told when they answer."

// NeedsTeamApproval is the open's sentence for an approval the team gives.
const NeedsTeamApproval = "This needs approval from someone on the team, and they have been asked. Tell the person " +
	"you are writing to that it is waiting for the team's approval and end your turn; you will be told when they " +
	"decide, or if nobody decides in time."

// Busy answers an open while another action's approval is still pending.
const Busy = "An earlier request of yours to run a command is still waiting for a person. Tell them you are " +
	"waiting for that answer and end your turn."

// The refusal classes an open may carry, and their sentences.
const (
	ClassTermsOverdue   = "terms_overdue"
	ClassApprovalsOff   = "approvals_off"
	ClassInvalidAction  = "invalid_action"
	ClassActionTooLong  = "action_too_long"
	ClassAskUnavailable = "ask_unavailable"
)

// Refusals is each refusal class's sentence.
var Refusals = map[string]string{
	ClassTermsOverdue: "This organization's owner must accept the updated terms before this agent can make " +
		"changes, so nothing ran; tell the person, and ask an owner of this organization to accept the terms in " +
		"Settings → Legal.",
	ClassApprovalsOff: "This agent is set never to ask for approval, so a command cannot run outside its sandbox. " +
		"Tell the person you cannot do it this way; an agent manager can change this in the agent's settings.",
	ClassInvalidAction: "The command's text is not valid and cannot be shown to a person, so it did not run. " +
		"Tell the person you could not run it.",
	ClassActionTooLong: "The command is too long to show a person, so it did not run. Use a shorter command, or " +
		"tell the person you could not run it.",
	ClassAskUnavailable: "This command needs a person's approval to run outside your sandbox, and no one is " +
		"present, so it did not run. Tell the person you could not do it this way.",
}

// The verdicts a person gives a harness approval: once only, either way.
const (
	VerdictAllowOnce = "allow_once"
	VerdictDenyOnce  = "deny_once"
)

// Answers is the answer message the platform posts for each verdict
// (KIND_APPROVAL_ANSWER_TEXT), the person's words in the transcript.
var Answers = map[string]string{
	VerdictAllowOnce: "Approved once — run the same command again exactly as you wrote it; it is allowed one time.",
	VerdictDenyOnce:  "Not approved — do not run it. Tell the person what you can do instead.",
}

// Expired is the note an expiry appends: nobody decided in time.
const Expired = "Nobody on the team approved the agent's request in time, so the action was not done. " +
	"Tell the person it did not happen; they can ask again."

// MaxActionRunes is the platform's bound on an action, in code points.
const MaxActionRunes = 8192

// FormRefusal is the class the platform refuses an action's form with — empty,
// a NUL, text that is not well-formed, or past MaxActionRunes — or "" when the
// form is acceptable.
func FormRefusal(action string) string {
	if action == "" || !utf8.ValidString(action) || strings.ContainsRune(action, 0) {
		return ClassInvalidAction
	}
	if utf8.RuneCountInString(action) > MaxActionRunes {
		return ClassActionTooLong
	}
	return ""
}
