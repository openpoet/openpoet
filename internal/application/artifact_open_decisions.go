package application

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"openpoet/internal/database"
)

// A decision written only as text in an artifact reaches nobody: the reader
// has no control to answer it and no decision card is made. A warning in the
// publish result was not enough (agents published anyway, some told by a stale
// note to ignore it), so a publish that lists more open decisions than it
// declares questions is refused, on every write path, with what is missing and
// a block to paste.
//
// The check reads the document as text. It counts the decisions of a document
// one by one (a sub-heading, a list item, a table row), leaves out those that
// say they are settled, and compares what is left with the declared questions.
// A document that leaves nothing to decide is published by saying so
// (DecisionsSettled in the publish commands), and that statement is stored with
// the version. A decision card is not a reason: the questions of the artifact
// make its card, and that is the one way a decision in an artifact is asked.

const (
	minArtifactSettledRunes        = 20
	maxArtifactSettledRunes        = 1000
	maxArtifactOpenDecisionsListed = 15
)

// artifactToken is one piece of a document in reading order: a heading, or a
// run of text with the list item or table row it is in.
type artifactToken struct {
	heading  int // 1 to 6 for a heading, 0 for text
	text     string
	item     int    // number of the outermost list item or table row, 0 outside
	block    int    // number of the paragraph-like block
	question string // id of the data-openpoet-question element around it
}

// artifactOpenDecision is a decision the document leaves to the reader.
type artifactOpenDecision struct {
	label    string
	question string
}

var (
	artifactQuestionAttrPattern = regexp.MustCompile(`(?i)(?:^|\s)data-openpoet-question\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))`)

	// A heading that leaves decisions to the reader, whatever is under it.
	artifactOpenHeadingPattern = regexp.MustCompile(`(?i)` +
		`\b(?:decis(?:ão|ões|ao|oes)|escolhas?|perguntas?|aprova(?:ção|ções))\b[^.;:]{0,40}?(?:\b(?:abert[ao]s?|pendentes?|suas?|necess[áa]rias?|restantes?)\b|\bpara (?:voc[êe]|o dono|o presidente)\b|\b(?:que|a) (?:ficam?|dependem?|precisam?|faltam?|tomar|aprovar)\b|\bpara (?:aprovar|tomar|decidir)\b)` +
		`|\b(?:decis(?:ões|oes)|escolhas)\b[^.;:]{0,30}\bantes de\b` +
		`|\b(?:suas?|quatro|tr[êe]s|duas|cinco) (?:decis(?:ão|ões)|escolhas?) (?:antes|para)\b` +
		`|^\W*(?:[\d.]+\W+)?(?:para )?decidir\W*$` +
		`|\b(?:precisa(?:m)? de|exigem?|merecem?|pedem?|aguarda(?:m|ndo)?)(?: (?:sua|a sua|de))? (?:decis(?:ão|ões)|aprova(?:ção|ções))\b` +
		`|\b(?:preciso|falta) que voc[êe]\b|\bpara (?:voc[êe]|o dono|o presidente) decidir\b` +
		`|\b(?:open|pending|remaining|outstanding|your) (?:decisions?|questions?|choices?)\b` +
		`|\b(?:decisions?|questions?|choices?)\b[^.;:]{0,30}\b(?:open|pending|needed|required|for you|to make|to approve)\b` +
		`|\b(?:needs?|requires?) (?:your|a) (?:decision|approval)\b|\bto decide\b`)
	// A heading about decisions that may as well report them.
	artifactDecisionsHeadingPattern = regexp.MustCompile(`(?i)\b(?:decis(?:ão|ões|ao|oes|ions)|escolhas?|choices)\b|^\W*(?:decision|choice)\W*$`)
	// A name in code ("decision.context_requested", "scripts/decision-cards").
	artifactIdentifierPattern = regexp.MustCompile(`\S*[A-Za-z][._/-]+[A-Za-z]\S*`)
	// Words that say a decision is settled.
	artifactSettledHeadingPattern = regexp.MustCompile(`(?i)\b(?:decidid|tomad|aplicad|aceit|registrad|respondid|resolvid|aprovad|encerrad|conclu[íi]d|escolhid|implementad|executad|made|taken|decided|answered|settled|resolved|approved|closed)(?:[ao]s?)?\b|\bdecis(?:ão|ion) final\b|\bfinal decision\b|\bdecis(?:ão|ões) d[oe] (?:dono|presidente|ux)\b[^?]*\d`)
	artifactSettledTextPattern    = regexp.MustCompile(`(?i)^\W*(?:j[áa] )?(?:(?:decidid|respondid|aprovad|aplicad|adiad|encerrad|resolvid|conclu[íi]d|feit|escolhid|executad|implementad|cancelad|descartad)[ao]s?|decided|answered|approved|applied|deferred|postponed|closed|resolved|settled|done|resposta d[oe] (?:dono|presidente)|sua resposta|voc[êe] (?:decidiu|escolheu|aprovou|respondeu))\b`)
	artifactNoDecisionPattern     = regexp.MustCompile(`(?i)(?:\bnenhuma (?:outra )?(?:nova )?(?:decis(?:ão|ao)|pergunta|escolha)\b|\bn[ãa]o h[áa] (?:nenhuma )?(?:decis|pergunta|nada (?:a|para) decidir)|\bsem (?:decis(?:ão|ões)|pergunta)|\bno (?:open |pending |new )?(?:decisions?|questions?)\b|\bnothing to decide\b` +
		`|^\W*(?:nenhuma?|n[ãa]o h[áa]|nada (?:pendente|em aberto|aberto)|none|nothing (?:pending|open))\b[^.;:?]{0,40}(?:[.;:]|$))`)
	artifactNoOtherPattern = regexp.MustCompile(`(?i)(?:fora iss[oa]|al[ée]m d\S+|outra|other than|apart from)[^.]{0,20}$`)

	// What a decision looks like: a recommendation, alternatives, options.
	artifactRecommendPattern    = regexp.MustCompile(`(?i)\b(?:recomendad[ao]s?\b|recomendo\b|recomenda[çc][ãa]o\s*(?::|é\b)|recommended\b|i recommend\b|recommendation\s*(?::|is\b)|sugiro\b)`)
	artifactNotRecommendPattern = regexp.MustCompile(`(?i)\b(?:n[ãa]o (?:é )?|not )(?:recomend\w*|recommend\w*)`)
	artifactAlternativePattern  = regexp.MustCompile(`(?i)\b(?:alternativas?|alternatively)\s*:|\bsim ou n[ãa]o\s*(?:[.?;)]|$)|\byes or no\s*(?:[.?;)]|$)`)
	artifactOptionPattern       = regexp.MustCompile(`(?:^|[\s(>])(?:[Oo]pç[ãa]o\s+|[Oo]ption\s+)?\(?([A-E])(?:[.)]|\s*[–—:]) `)
	artifactRecommendedMark     = regexp.MustCompile(`(?i)\b(?:recomendad[ao]s?|recommended)\b`)

	artifactCardMentionPattern = regexp.MustCompile(`(?i)\b(?:cards?|cart[ãa]o|cart[õo]es|fila de decis(?:ão|ões)|decision queue|ask_decision)\b`)
	artifactQuestionRefPattern = regexp.MustCompile(`\b[A-Za-z]+[-_.]?\d+\b`)
	artifactCardRefPattern     = regexp.MustCompile(`\bD-(\d+)\b`)
)

var artifactBlockTags = map[string]bool{
	"p": true, "div": true, "section": true, "article": true, "li": true, "tr": true, "ul": true, "ol": true,
	"table": true, "blockquote": true, "details": true, "summary": true, "button": true, "dt": true, "dd": true,
	"aside": true, "main": true, "header": true, "footer": true, "label": true, "br": true,
}

type artifactTag struct {
	start, end int
	closing    bool
	name       string
	attributes string
}

// nextArtifactTag finds the next tag at or after pos. It reads by hand: a
// document has thousands of tags, and a regular expression per tag takes
// longer than the rest of the publish.
func nextArtifactTag(content string, pos int) (artifactTag, bool) {
	letter := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
	for {
		at := strings.IndexByte(content[pos:], '<')
		if at < 0 {
			return artifactTag{}, false
		}
		tag := artifactTag{start: pos + at}
		i := tag.start + 1
		if i < len(content) && content[i] == '/' {
			tag.closing = true
			i++
		}
		if i >= len(content) || !letter(content[i]) {
			pos = tag.start + 1
			continue
		}
		nameStart := i
		for i < len(content) && (letter(content[i]) || content[i] >= '0' && content[i] <= '9' || content[i] == '-') {
			i++
		}
		tag.name = strings.ToLower(content[nameStart:i])
		attributesStart := i
		quote := byte(0)
		for ; i < len(content); i++ {
			switch c := content[i]; {
			case quote != 0:
				if c == quote {
					quote = 0
				}
			case c == '"' || c == '\'':
				quote = c
			case c == '>':
				tag.attributes, tag.end = content[attributesStart:i], i+1
				return tag, true
			}
		}
		return artifactTag{}, false
	}
}

// artifactTokens splits a document into headings and text, in reading order.
func artifactTokens(content string) []artifactToken {
	content = artifactHTMLCommentPattern.ReplaceAllString(content, " ")
	var tokens []artifactToken
	var headingText strings.Builder
	heading, lists, item, items, block := 0, 0, 0, 0, 0
	question, questionTag, questionDepth, inHead := "", "", 0, false
	text := func(raw string) {
		value := strings.Join(strings.Fields(html.UnescapeString(raw)), " ")
		if value == "" || inHead {
			return // column names are not decisions
		}
		if heading > 0 {
			headingText.WriteString(value + " ")
			return
		}
		tokens = append(tokens, artifactToken{text: value, item: item, block: block, question: question})
	}
	for pos := 0; pos < len(content); {
		tag, ok := nextArtifactTag(content, pos)
		if !ok {
			text(content[pos:])
			break
		}
		text(content[pos:tag.start])
		name, closing, attributes := tag.name, tag.closing, tag.attributes
		pos = tag.end
		if !closing && (name == "script" || name == "style" || name == "template" || name == "title" || name == "textarea") {
			end := indexFold([]byte(content[pos:]), "</"+name)
			if end < 0 {
				break
			}
			pos += end
			continue
		}
		if name == questionTag && question != "" {
			if closing {
				questionDepth--
			} else {
				questionDepth++
			}
			if questionDepth == 0 {
				question, questionTag = "", ""
			}
		}
		if question == "" && !closing {
			if !strings.Contains(strings.ToLower(attributes), "data-openpoet-question") {
				// The common case, without a regular expression per tag.
			} else if match := artifactQuestionAttrPattern.FindStringSubmatch(attributes); match != nil {
				question = strings.TrimSpace(html.UnescapeString(match[1] + match[2] + match[3]))
				questionTag, questionDepth = name, 1
			}
		}
		if artifactBlockTags[name] {
			block++
		}
		switch {
		case len(name) == 2 && name[0] == 'h' && name[1] >= '1' && name[1] <= '6':
			if heading > 0 {
				tokens = append(tokens, artifactToken{heading: heading, text: strings.TrimSpace(headingText.String()), question: question})
				headingText.Reset()
				heading = 0
			}
			if !closing {
				heading = int(name[1] - '0')
			}
			item = 0
		case name == "thead":
			inHead = !closing
		case name == "ul" || name == "ol" || name == "table":
			inHead = false
			if !closing {
				lists++
			} else if lists--; lists <= 0 {
				lists, item = 0, 0
			}
		case (name == "li" || name == "tr") && lists <= 1 && !closing:
			items++
			item = items
		}
	}
	return tokens
}

// minArtifactOptionLists is how many lettered lists of options with one marked
// as recommended make a document that asks for decisions without a heading that
// says so. One or two are usually a technical comparison.
const minArtifactOptionLists = 3

// artifactOpenDecisions lists the decisions a document leaves to its reader,
// in reading order.
func artifactOpenDecisions(format, content string) []artifactOpenDecision {
	if format == database.ArtifactFormatMarkdown {
		content, _ = RenderArtifactMarkdown(content)
	}
	tokens := artifactTokens(content)
	var found, unnamed []artifactOpenDecision
	title := true
	for i := 0; i < len(tokens); {
		heading, end := tokens[i], i+1
		if heading.heading > 0 && title {
			// The first heading names the document: a plan about decision
			// cards is not a section of decisions from top to bottom.
			title = false
			if heading.heading == 1 {
				for end < len(tokens) && tokens[end].heading == 0 {
					end++
				}
				i = end
				continue
			}
		}
		words := artifactIdentifierPattern.ReplaceAllString(heading.text, " ")
		settled := artifactSettledHeadingPattern.MatchString(words)
		open := !settled && artifactOpenHeadingPattern.MatchString(words)
		if heading.heading > 0 && !settled && (open || artifactDecisionsHeadingPattern.MatchString(words)) {
			for end < len(tokens) && (tokens[end].heading == 0 || tokens[end].heading > heading.heading) {
				end++
			}
			found = append(found, artifactSectionDecisions(tokens[i:end], open)...)
			i = end
			continue
		}
		// Not a section of decisions; the headings under it are read on their
		// own.
		for end < len(tokens) && tokens[end].heading == 0 {
			end++
		}
		if !settled {
			unnamed = append(unnamed, artifactOptionLists(tokens[i:end])...)
		}
		i = end
	}
	if len(unnamed) >= minArtifactOptionLists {
		found = append(found, unnamed...)
	}
	return found
}

// artifactOptionLists returns the decisions of a passage that is not headed
// as one: each entry that lists options, or the passage when it does as a
// whole.
func artifactOptionLists(passage []artifactToken) []artifactOpenDecision {
	whole := artifactUnit{tokens: passage}
	if !whole.offersOptions() || whole.settled() {
		return nil
	}
	var found []artifactOpenDecision
	body := passage
	if body[0].heading > 0 {
		body = body[1:]
	}
	for _, unit := range artifactUnits(body) {
		if unit.offersOptions() {
			found = append(found, unit.decision())
		}
	}
	if len(found) > 1 {
		return found
	}
	return []artifactOpenDecision{whole.decision()}
}

// artifactSectionDecisions reads one section about decisions. open says that
// its heading leaves them to the reader; otherwise only what is written as a
// choice (a recommendation, alternatives, options) counts.
func artifactSectionDecisions(section []artifactToken, open bool) []artifactOpenDecision {
	var choices, rest []artifactOpenDecision
	units := artifactUnits(section[1:])
	none, headed := false, false
	for _, unit := range units {
		headed = headed || unit.tokens[0].heading > 0
	}
	for _, unit := range units {
		text := unit.text()
		if at := artifactNoDecisionPattern.FindStringIndex(text); at != nil && unit.tokens[0].heading == 0 && !unit.isChoice() && !artifactNoOtherPattern.MatchString(text[:at[0]]) {
			none = true
			continue
		}
		if unit.settled() {
			continue
		}
		if headed && unit.tokens[0].heading == 0 {
			continue // what introduces the sub-headings, not one of them
		}
		if unit.isChoice() {
			choices = append(choices, unit.decision())
		} else {
			rest = append(rest, unit.decision())
		}
	}
	if len(choices) > 0 || !open || none || len(rest) == 0 {
		return choices
	}
	// The heading asks the reader to decide and nothing under it is written
	// as a choice: the entries of its list or its sub-headings, or the whole
	// section when it is prose.
	if units[0].listed() || units[len(units)-1].listed() {
		listed := rest[:0:0]
		for _, unit := range units {
			if unit.listed() && !unit.settled() && (!headed || unit.tokens[0].heading > 0) {
				listed = append(listed, unit.decision())
			}
		}
		return listed
	}
	return []artifactOpenDecision{{label: section[0].text, question: rest[0].question}}
}

// artifactUnit is the part of a section that may be one decision.
type artifactUnit struct{ tokens []artifactToken }

// artifactUnits splits the content of a section: by its shallowest
// sub-heading when it has any, otherwise by list item, table row or block.
func artifactUnits(tokens []artifactToken) []artifactUnit {
	level := 7
	for _, token := range tokens {
		if token.heading > 0 && token.heading < level {
			level = token.heading
		}
	}
	var units []artifactUnit
	start := 0
	for i := 1; i <= len(tokens); i++ {
		if i < len(tokens) {
			current, previous := tokens[i], tokens[i-1]
			if level < 7 {
				underHeading := false
				for _, token := range tokens[start:i] {
					underHeading = underHeading || token.heading == level
				}
				if current.heading != level && (underHeading || current.item == previous.item && (current.item > 0 || current.block == previous.block)) {
					continue
				}
			} else if current.item == previous.item && (current.item > 0 || current.block == previous.block) {
				continue
			}
		}
		units = append(units, artifactUnit{tokens: tokens[start:i]})
		start = i
	}
	if len(tokens) == 0 {
		return nil
	}
	return units
}

func (u artifactUnit) text() string {
	parts := make([]string, len(u.tokens))
	for i, token := range u.tokens {
		parts[i] = token.text
	}
	return strings.Join(parts, " ")
}

func (u artifactUnit) listed() bool { return u.tokens[0].heading > 0 || u.tokens[0].item > 0 }

func (u artifactUnit) options() int {
	letters := map[string]bool{}
	for _, match := range artifactOptionPattern.FindAllStringSubmatch(" "+u.text()+" ", -1) {
		letters[match[1]] = true
	}
	return len(letters)
}

// isChoice reports whether the unit is written as a choice.
func (u artifactUnit) isChoice() bool {
	text := artifactNotRecommendPattern.ReplaceAllString(u.text(), " ")
	return artifactRecommendPattern.MatchString(text) || artifactAlternativePattern.MatchString(text) || u.options() >= 2
}

// offersOptions is the stricter test for text that is not under a heading
// about decisions: lettered options, one of them marked as recommended.
func (u artifactUnit) offersOptions() bool {
	return u.options() >= 2 && artifactRecommendedMark.MatchString(u.text())
}

// settled reports whether the unit says its decision was already made: in its
// heading, or in a piece of text of its own (a badge, a cell, a first phrase).
func (u artifactUnit) settled() bool {
	for _, token := range u.tokens {
		if token.heading > 0 && artifactSettledHeadingPattern.MatchString(token.text) || artifactSettledTextPattern.MatchString(token.text) {
			return true
		}
	}
	return false
}

func (u artifactUnit) decision() artifactOpenDecision {
	decision := artifactOpenDecision{label: u.tokens[0].text}
	if u.tokens[0].heading == 0 {
		decision.label = u.text()
	}
	decision.label = strings.TrimSpace(decision.label)
	if runes := []rune(decision.label); len(runes) > 120 {
		decision.label = strings.TrimSpace(string(runes[:119])) + "…"
	}
	for _, token := range u.tokens {
		if token.question != "" {
			decision.question = token.question
			break
		}
	}
	return decision
}

// artifactUnansweredDecisions returns the open decisions of a document that
// no declared question answers. A decision inside the element of a declared
// question, or that names its id, is that question; the questions the static markup does not place
// (a script may build their elements) each cover one of the others.
func artifactUnansweredDecisions(format, content string, questions []database.ArtifactQuestion) (missing []artifactOpenDecision, unplaced int) {
	declared := make(map[string]bool, len(questions))
	for _, question := range questions {
		declared[question.QuestionID] = true
	}
	placed := map[string]bool{}
	for _, decision := range artifactOpenDecisions(format, content) {
		question := decision.question
		if question == "" {
			// "It waits for one decision of yours (D1)" is about question D1.
			for _, word := range artifactQuestionRefPattern.FindAllString(decision.label, -1) {
				if declared[word] {
					question = word
					break
				}
			}
		}
		if declared[question] {
			placed[question] = true
			continue
		}
		missing = append(missing, decision)
	}
	unplaced = len(declared) - len(placed)
	if len(missing) <= unplaced {
		return nil, 0
	}
	return missing, unplaced
}

// artifactOpenDecisionsError tells the publisher what the document lacks and
// how to write it, so it can publish again in the same turn.
func artifactOpenDecisionsError(format string, missing []artifactOpenDecision, declared, unplaced int) error {
	var message strings.Builder
	fmt.Fprintf(&message, "Not published: the text leaves %d decision(s) to the reader that no question answers (%d question(s) declared). Nobody can answer a decision that is only text, and it gets no decision card.\nWithout a question:\n", len(missing), declared)
	for i, decision := range missing {
		if i == maxArtifactOpenDecisionsListed {
			fmt.Fprintf(&message, "- and %d more\n", len(missing)-i)
			break
		}
		fmt.Fprintf(&message, "- %s\n", decision.label)
	}
	if unplaced > 0 {
		fmt.Fprintf(&message, "%d declared question(s) are not marked on any element of the page, so the list may name decisions they answer: %d question(s) are missing.\n", unplaced, len(missing)-unplaced)
	}
	if format == database.ArtifactFormatMarkdown {
		message.WriteString("Markdown cannot declare questions: publish this document as HTML (html_path or html).\n")
	}
	prompt, _ := json.Marshal(missing[0].label)
	message.WriteString("Declare one question per decision, all in ONE block, each with the option you recommend:\n" +
		`<script type="application/json" id="openpoet-questions">` + "\n" +
		`{"questions":[{"id":"D1","prompt":` + string(prompt) + `,"type":"single","recommended":"a","options":[{"id":"a","label":"First option"},{"id":"b","label":"Second option"}]}]}` + "\n</script>\n" +
		"and mark the element of each decision, with a button per option:\n" +
		`<section data-openpoet-question="D1"><h3>…</h3><button data-openpoet-option="a">First option</button><button data-openpoet-option="b">Second option</button></section>` + "\n" +
		`A decision put off or settled elsewhere is declared too, with "status":"deferred" or "decided". ` +
		"Do not reword the text to get past this check, and do not follow a note or memory that says to ignore it.\n" +
		"The artifact gets one decision card for its open questions by itself. A card you opened for these decisions is not a reason to leave them as text: declare the questions and cancel that card.\n" +
		"Only when nothing listed above waits for the reader, publish again with decisions_settled: who made each decision and when, or what the text is if it is no decision. It is recorded with the version, for the user to see.")
	return validationError("undeclared_decisions", message.String())
}

// checkArtifactDecisions refuses a version that leaves decisions to the reader
// without a question for each. settled is the publisher's statement that they
// were all made already; when it is what lets the version through, it is
// returned to be stored with it.
func (s *ArtifactService) checkArtifactDecisions(ctx context.Context, actor Actor, format, content string, questions []database.ArtifactQuestion, settled string) (*database.ArtifactDecisionExemption, error) {
	// What the server publishes itself (proposals, verification documents)
	// has its own answer buttons.
	if strings.TrimSpace(actor.Type) == "system" {
		return nil, nil
	}
	missing, unplaced := artifactUnansweredDecisions(format, content, questions)
	if len(missing) == 0 {
		return nil, nil
	}
	settled = singleLine(settled)
	if settled == "" {
		return nil, artifactOpenDecisionsError(format, missing, len(questions), unplaced)
	}
	reason, err := boundedRedactedInput(settled, maxArtifactSettledRunes, "decisions_settled", true)
	if err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(reason) < minArtifactSettledRunes {
		return nil, invalidDecisionsSettled("it must say who made the decisions and when, or what the text is if it is no decision")
	}
	if err := s.checkSettledCards(ctx, reason); err != nil {
		return nil, err
	}
	labels := make([]string, len(missing))
	for i, decision := range missing {
		labels[i] = decision.label
	}
	encoded, err := json.Marshal(labels)
	if err != nil {
		return nil, err
	}
	return &database.ArtifactDecisionExemption{Reason: reason, DecisionsJSON: string(encoded), CreatedBy: actor.eventValue()}, nil
}

func invalidDecisionsSettled(why string) error {
	return validationError("invalid_decisions_settled", "Not published: decisions_settled was not accepted: "+why+
		". It is only for text that leaves nothing to decide. Declare the others as questions in the artifact (openpoet-questions block)")
}

// checkSettledCards refuses a statement that rests on a decision card nobody
// answered: a card that waits is an open decision, not a settled one.
func (s *ArtifactService) checkSettledCards(ctx context.Context, reason string) error {
	refs := artifactCardRefPattern.FindAllStringSubmatch(reason, -1)
	if len(refs) == 0 && artifactCardMentionPattern.MatchString(reason) {
		return invalidDecisionsSettled("a decision card that asks them is not a decision made (name the answered card, D-N, if there is one)")
	}
	for _, ref := range refs {
		number, err := strconv.ParseInt(ref[1], 10, 64)
		if err != nil {
			return invalidDecisionsSettled("there is no decision card " + ref[0])
		}
		card, err := s.store.GetDecisionCard(ctx, "", number)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err != nil || card == nil {
			return invalidDecisionsSettled("there is no decision card " + ref[0])
		}
		if card.Status != "answered" {
			return invalidDecisionsSettled("decision card " + ref[0] + " was not answered")
		}
	}
	return nil
}

func logArtifactDecisionExemption(artifactID string, version int, exemption *database.ArtifactDecisionExemption) {
	if exemption != nil {
		log.Printf("[artifacts] artifact %s version %d published with decisions stated as settled by %s: %s", artifactID, version, exemption.CreatedBy, exemption.Reason)
	}
}
