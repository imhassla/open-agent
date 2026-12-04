package agent

import (
	"regexp"
	"strings"
)

// maxNarrationNudges bounds the "you said it but did not do it" re-prompt
// per Send. Past it, a reply that still only announces work ends the Send as
// a "no_action" partial — a stop, so the session keeps the turn's context
// for "continue" — instead of passing the announcement off as an answer.
const maxNarrationNudges = 2

// narrationNote follows a reply that announced a step without taking it.
const narrationNote = "(you said what you are going to do but made no tool call, so nothing happened. " +
	"Make the tool call now. If the task is already done, give the final answer instead: what was done and how it was verified.)"

// reAnnounce matches the last line of a reply that announces the next step
// ("Let me read the file.", "Now I'll run the tests:", "Сейчас прочитаю
// файл") rather than reporting a result.
var reAnnounce = regexp.MustCompile(`(?i)^(?:(?:ok(?:ay)?|alright|now|next|so|first|then|great|good)[,.!]?\s+)*` +
	`(?:let me|let's|i'll|i will|i'm going to|i am going to|i need to|i'm gonna|going to|` +
	`сейчас|теперь|давай(?:те)?|далее|я (?:сейчас |теперь )?(?:прочитаю|запущу|посмотрю|проверю|открою|изучу|сделаю))(?:\s|[,.:!]|$)`)

// announcesAction reports whether a tool-free reply only announces work: it
// is short and its last line says what the model is about to do.
func announcesAction(text string) bool {
	t := strings.TrimSpace(stripThink(text))
	if t == "" || len(t) > 600 {
		return false
	}
	last := t
	if i := strings.LastIndexByte(t, '\n'); i >= 0 {
		last = strings.TrimSpace(t[i+1:])
	}
	if strings.HasSuffix(last, ":") {
		return true
	}
	lower := strings.ToLower(last)
	if strings.HasPrefix(lower, "let me know") {
		return false
	}
	return reAnnounce.MatchString(last)
}
