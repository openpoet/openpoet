package configsync

import (
	"strings"
	"testing"
)

func TestSteeringBlockSendsEveryDecisionThroughACard(t *testing.T) {
	block := OpenPoetDocsInstructionBlock()
	for _, want := range []string{
		"## Every decision for the user goes through a decision card",
		"`openpoet_ask_decision`",
		"Never end a turn with a question for the user that has\n  no card",
		"OpenPoet turns the open\n  questions into a decision card",
		"answered by the automation operator, not by a card",
		"cli call openpoet_ask_decision",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("steering block lacks %q", want)
		}
	}
	if !strings.HasPrefix(block, docsSteeringBegin) || !strings.HasSuffix(strings.TrimSpace(block), docsSteeringEnd) {
		t.Fatal("the decision section must stay inside the managed markers, so a sync replaces it in place")
	}
}
