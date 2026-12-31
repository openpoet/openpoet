package handlers

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"openpoet/internal/application"
)

// The texts of the cards OpenPoet writes itself, from an artifact's
// questions, a session's prompt or the end of a turn. Nothing in them is cut
// in the middle: a text goes whole when it fits and in whole sentences or
// whole lines when it does not. Where a card comes from (project, session,
// task, artifact) has fields of its own, so the texts never repeat it.

const (
	decisionTitleLimit   = application.MaxDecisionQuestionRunes
	decisionContextLimit = application.MaxDecisionMonitorContextRunes
	// decisionSummaryLimit keeps the summary of an artifact short beside the
	// decisions, which are what the card is for.
	decisionSummaryLimit = 600
)

// decisionAbbreviations end in a period that does not end a sentence.
const decisionAbbreviations = `sra?|dra?|ex|p\.ex|pág|art|núm|mrs?|ms|vs|e\.g|i\.e|aprox|av|pç|tel|profa?|eng|etc|nº|no|fig|cap|ltda|cia|ltd|inc`

const (
	sentenceMarks   = ".!?…"
	sentenceOpeners = "*_`[«“\"'("
	sentenceClosers = ")]}\"'»”’*_`"
)

// goesOn reports whether what starts at a position continues what comes before
// it: it begins in lower case.
func goesOn(runes []rune, at int) bool {
	for at < len(runes) && strings.ContainsRune(sentenceOpeners, runes[at]) {
		at++
	}
	return at < len(runes) && unicode.IsLower(runes[at])
}

var continuedNumber = regexp.MustCompile(`^[*(\["'«“]*\d+(?:[^\d.)]|[.)]\S|$)`)

// lineGoesOn is goesOn for the start of a line, where a number that marks no
// item ("2. ") also continues the line before: "2.5", "15 de".
func lineGoesOn(runes []rune, at int) bool {
	return goesOn(runes, at) || continuedNumber.MatchString(string(runes[at:min(at+12, len(runes))]))
}

// sentenceEnds returns where each sentence of a text ends, in runes. A line
// break ends one, unless the next line goes on. Inside a line it is the space
// after a mark, when nothing opened is still open, the word is no abbreviation
// and what follows does not go on. When in doubt it does not end. The last one
// is the end of the text.
func sentenceEnds(runes []rune) []int {
	var ends []int
	start := 0
	for i, r := range runes {
		if r != '\n' && r != ' ' || i < start {
			continue
		}
		next := i + 1
		for next < len(runes) && (runes[next] == ' ' || runes[next] == '\t') {
			next++
		}
		if r == '\n' {
			if lineGoesOn(runes, next) || (i > 0 && runes[i-1] == '\\') {
				continue
			}
		} else {
			if !strings.ContainsRune(sentenceMarks+sentenceClosers, runes[max(i-1, 0)]) || next == len(runes) || runes[next] == '\n' {
				continue
			}
			// A remark in parentheses, the flag of a command and its next line go with it.
			if strings.ContainsRune("(\\", runes[next]) || goesOn(runes, next) || (runes[next] == '-' && next+1 < len(runes) && runes[next+1] != ' ') {
				continue
			}
			if said := string(runes[start:i]); !nothingOpen(said) || !endsSentence(strings.TrimRight(said, sentenceClosers)) {
				continue
			}
		}
		if i > start {
			ends = append(ends, i)
		}
		start = i + 1
	}
	if start < len(runes) {
		ends = append(ends, len(runes))
	}
	return ends
}

// endsSentence reports whether a text ends in a mark that ends a sentence, and
// not in the period of an abbreviation, of initials or of a numbered item.
func endsSentence(text string) bool {
	last, _ := utf8.DecodeLastRuneInString(text)
	return strings.ContainsRune(sentenceMarks, last) && (last != '.' || !notAnEnd.MatchString(text))
}

// notAnEnd matches "J.", "S.A.", "git add .", and "1." at the start of a line or
// after a mark.
var notAnEnd = regexp.MustCompile(`(?i)(?:(?:^|[\s(])(?:\pL\.)*\pL?\.|(?:^|\n|[.:;,!?…)]\s)\s*\(?\d{1,3}\.|(?:^|[\s(])(?:` + decisionAbbreviations + `)\.)$`)

// nothingOpen reports whether a text closes the quotes, the brackets and the
// marks it opens.
func nothingOpen(text string) bool {
	for _, pair := range []string{"()", "[]", "«»", "“”"} {
		marks := []rune(pair)
		if strings.Count(text, string(marks[0])) > strings.Count(text, string(marks[1])) {
			return false
		}
	}
	return strings.Count(text, "\"")%2 == 0 && strings.Count(text, "`")%2 == 0 && strings.Count(text, "**")%2 == 0
}

// splitSentences cuts a text after each sentence.
func splitSentences(text string) []string {
	runes := []rune(strings.TrimSpace(text))
	var out []string
	start := 0
	for _, end := range sentenceEnds(runes) {
		if piece := strings.TrimSpace(string(runes[start:end])); piece != "" {
			out = append(out, piece)
		}
		start = end
	}
	return out
}

// fitSentences returns the text when it has at most limit characters, and
// otherwise as many of its first sentences as fit, "" when not even one does.
func fitSentences(text string, limit int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= limit {
		return string(runes)
	}
	fits := 0
	for _, end := range sentenceEnds(runes) {
		if end > limit {
			break
		}
		fits = end
	}
	return strings.TrimSpace(string(runes[:fits]))
}

// decisionQuestionThere follows a question too long for a card.
const decisionQuestionThere = "A pergunta inteira está na sessão."

// fitRest fits a text whose question the title already asks: its first
// sentences, and the line that says there is more.
func fitRest(text string, limit int, more string) string {
	if text = strings.TrimSpace(text); utf8.RuneCountInString(text) <= limit {
		return text
	}
	return strings.TrimSpace(fitSentences(text, limit-utf8.RuneCountInString(more)-1) + "\n" + more)
}

// fitQuestion fits a long text that asks something: when it cannot go whole,
// what it asks stays, every question of it, then what comes after the last
// one, and the explanation before gives way, which the line more says at the
// end. Questions too long by themselves are left to the session, and the text
// says so.
func fitQuestion(text string, limit int, more string) string {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	before, asked, after := splitRequest(text)
	if n := lineSize(asked); n > 0 && n+lineSize(more) <= limit+1 {
		return fitAround(before, asked, after, limit, more)
	}
	if room := limit - utf8.RuneCountInString(decisionQuestionThere) - 1; room >= -1 { // -1: only the notice fits
		return strings.TrimSpace(fitSentences(text, room) + "\n" + decisionQuestionThere)
	}
	return fitSentences(text, limit)
}

// fitDetails is a text without the question the title took from it. What comes
// after the question is said of it ("it deletes the backup"), so when not
// everything fits it does not give way to the explanation before.
func fitDetails(text, title string, limit int, more string) string {
	if rest := withoutSentence(text, title); utf8.RuneCountInString(rest) <= limit {
		return rest
	}
	before, after, _ := aroundSentence(text, title)
	return fitAround(before, "", after, limit, more)
}

// fitAround joins, one per line, what must stay with the first sentences of
// what comes before and after it. The text after goes whole when the room takes
// it, and otherwise has its first sentence, or half of the room if that is more.
func fitAround(before, keep, after string, limit int, more string) string {
	room := limit + 1 - lineSize(keep) - lineSize(more)
	if lineSize(after) > room {
		after = fitSentences(after, min(max(room-lineSize(before), room/2, lineSize(firstSentence(after))), room)-1)
	}
	before = fitSentences(before, room-lineSize(after)-1)
	var lines []string
	for _, line := range []string{before, keep, after, more} {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// firstSentence is the first sentence of a text, "" when it has none.
func firstSentence(text string) string {
	if sentences := splitSentences(text); len(sentences) > 0 {
		return sentences[0]
	}
	return ""
}

// lineSize is what a text takes as a line, with its line break.
func lineSize(text string) int {
	if text == "" {
		return 0
	}
	return utf8.RuneCountInString(text) + 1
}

// splitRequest parts a text into what it asks, one question per line, and what
// comes before and after its last question. A text without a question asks in
// its last sentence.
func splitRequest(text string) (before, asked, after string) {
	questions := questionsIn(text)
	if len(questions) == 0 {
		if sentences := splitSentences(text); len(sentences) > 0 {
			questions = sentences[len(sentences)-1:]
		} else {
			return "", "", ""
		}
	}
	before, after, _ = aroundSentence(text, questions[len(questions)-1])
	for _, question := range questions[:len(questions)-1] {
		before = withoutSentence(before, question)
	}
	return before, strings.Join(questions, "\n"), after
}

// requestRoom is the room a text needs so that fitQuestion keeps what it asks
// and what comes after, or at least the first sentence of it, or nothing of it
// when not even that fits. The whole text needs no room for the line more: it
// goes whole when that takes no more than leaving something out. A text without
// a question may ask anywhere: it needs all of its own.
func requestRoom(text string, limit int, more string) int {
	whole := utf8.RuneCountInString(strings.TrimSpace(text))
	_, asked, after := splitRequest(text)
	if whole <= limit && (len(questionsIn(text)) == 0 || whole <= lineSize(asked)+lineSize(after)+lineSize(more)) {
		return whole
	}
	for _, kept := range []string{after, firstSentence(after), ""} {
		if need := lineSize(asked) + lineSize(kept) + lineSize(more); need <= limit {
			return need
		}
	}
	return 0
}

// questionMark is a "?" that asks: a space, a dash or the end comes after it
// and its punctuation ("?:", "?,", "?—"), or a remark after a word ("Seguir?(sim)").
// The one of an address ("?a=1") or of code ("user?.name", "fn?.()", "(?:a)")
// does not.
var questionMark = regexp.MustCompile(`\?[^\pL\pN\s_=&%/#(\[{]*(?:\s|[—–]|$)|[\pL\pN]\?\([\pL\pN]`)

// questionsIn returns the sentences of a text that have a question in them,
// even one that does not end the sentence.
func questionsIn(text string) []string {
	var out []string
	for _, sentence := range splitSentences(text) {
		if questionMark.MatchString(sentence) {
			out = append(out, sentence)
		}
	}
	return out
}

// fitShares fits several texts that ask something in limit characters, one per
// line: the short ones whole, and the long ones share the room that is left.
// The caller says once what was left out.
func fitShares(texts []string, limit int) []string {
	order := make([]int, len(texts))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return utf8.RuneCountInString(texts[order[a]]) < utf8.RuneCountInString(texts[order[b]])
	})
	out := make([]string, len(texts))
	for n, i := range order {
		out[i] = oneLine(fitQuestion(texts[i], limit/(len(texts)-n)-1, ""))
		limit -= utf8.RuneCountInString(out[i]) + 1
	}
	return out
}

// asks reports whether a sentence is a question, with a remark in parentheses
// after it or not.
func asks(sentence string) bool {
	question := withoutRemark(sentence)
	end := strings.TrimRight(question, sentenceMarks+sentenceClosers)
	return strings.Contains(question[len(end):], "?")
}

// withoutRemark is a question without the remark in parentheses that ends the
// sentence. One in the middle of a sentence is part of it.
func withoutRemark(sentence string) string {
	for from := 0; ; {
		at := strings.Index(sentence[from:], "? (")
		if at < 0 {
			return sentence
		}
		from += at + 1
		open := 0
		for i, r := range sentence[from:] {
			if r == '(' {
				open++
			} else if r == ')' {
				if open--; open == 0 {
					if strings.Trim(sentence[from+i:], sentenceMarks+sentenceClosers) == "" {
						return sentence[:from]
					}
					break
				}
			}
		}
	}
}

// fitWords is the last resort for a text that must be shown and is longer than
// a card can carry. What it cuts always ends in "…": after a whole sentence or
// a whole word when that keeps at least half of the room, else (a long
// address) where the room ends. The caller puts the whole text elsewhere on
// the card when it can.
func fitWords(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	if limit <= 0 {
		return ""
	}
	if whole := fitSentences(text, limit-2); whole != "" && utf8.RuneCountInString(whole) >= limit/2 {
		return whole + " …"
	}
	head := string(runes[:limit-1])
	if at := strings.LastIndexFunc(head, unicode.IsSpace); at > 0 && utf8.RuneCountInString(head[:at]) >= limit/2 {
		head = strings.TrimRightFunc(head[:at], func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) })
	}
	return head + "…"
}

// fitBlocks joins as many whole blocks as fit in limit characters. When some
// are left out it ends with the line more(n) gives for the n left out.
func fitBlocks(blocks []string, limit int, more func(left int) string) string {
	all := strings.Join(blocks, "\n")
	if utf8.RuneCountInString(all) <= limit {
		return all
	}
	size := 0
	for i, block := range blocks {
		size += utf8.RuneCountInString(block) + 1
		tail := more(len(blocks) - i)
		if size+utf8.RuneCountInString(tail) > limit {
			kept := append([]string(nil), blocks[:i]...)
			if used := size - utf8.RuneCountInString(block) - 1; used < limit/2 {
				// One long paragraph: its first sentences rather than nothing.
				if head := fitSentences(block, limit-used-utf8.RuneCountInString(tail)-1); head != "" {
					kept = append(kept, head)
				}
			}
			return strings.Join(append(kept, tail), "\n")
		}
	}
	return all
}

// decisionTitle is the title of a card about a text: the text itself when it
// fits, else the question in it. It returns "" when neither fits or when the
// text asks more than one thing (a "yes" to the last question could be a "no"
// to the first), and whether the title is the whole text.
func decisionTitle(text string, limit int) (title string, whole bool) {
	if line := oneLine(text); utf8.RuneCountInString(line) <= limit {
		return line, true
	}
	if asked := questionsIn(text); len(asked) == 1 && asks(asked[0]) {
		if question := oneLine(asked[0]); utf8.RuneCountInString(question) <= limit {
			return question, false
		}
	}
	return "", false
}

// withoutSentence drops what the title already says from a text (see
// aroundSentence).
func withoutSentence(text, sentence string) string {
	before, after, found := aroundSentence(text, sentence)
	if !found {
		return before
	}
	return strings.TrimSpace(before + "\n" + after)
}

// aroundSentence is what comes before and after what the title already says:
// the last sentence, or sentences in a row, that say exactly that, on one line
// or over several. The remark in parentheses after it stays. A text that does
// not say it is all before.
func aroundSentence(text, sentence string) (before, after string, found bool) {
	runes, sentence := []rune(strings.TrimSpace(text)), oneLine(sentence)
	if oneLine(text) == sentence {
		return "", "", true
	}
	type piece struct {
		from, to int
		text     string
	}
	var pieces []piece
	start := 0
	for _, end := range sentenceEnds(runes) {
		if line := oneLine(string(runes[start:end])); line != "" {
			pieces = append(pieces, piece{start, end, line})
		}
		start = end
	}
	from, to := 0, 0
	for i := range pieces {
		rest := sentence
		for _, p := range pieces[i:] {
			after, ok := strings.CutPrefix(rest, p.text)
			if !ok {
				if strings.HasSuffix(rest, "?") && strings.HasPrefix(p.text, rest+" (") {
					for at := p.from; at < p.to; at++ {
						if runes[at] == '(' && oneLine(string(runes[p.from:at])) == rest {
							from, to = pieces[i].from, at
							break
						}
					}
				}
				break
			}
			if after == "" {
				from, to = pieces[i].from, p.to
				break
			}
			if rest, ok = strings.CutPrefix(after, " "); !ok {
				break // it ends inside a word of the title
			}
		}
	}
	if to == 0 {
		return string(runes), "", false
	}
	return strings.TrimSpace(string(runes[:from])), strings.TrimSpace(string(runes[to:])), true
}

// plural picks the wording for n; "%d" in many is n.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return strings.ReplaceAll(many, "%d", strconv.Itoa(n))
}

// joinParagraphs joins the parts that have text with a blank line.
func joinParagraphs(parts ...string) string {
	var kept []string
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "\n\n")
}
