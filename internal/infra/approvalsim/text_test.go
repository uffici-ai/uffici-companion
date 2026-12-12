package approvalsim

import (
	"strings"
	"testing"
)

func TestFormRefusal(t *testing.T) {
	cases := map[string]string{
		"npm test":                            "",
		"":                                    ClassInvalidAction,
		"echo \x00":                           ClassInvalidAction,
		"bad \xff":                            ClassInvalidAction,
		strings.Repeat("é", MaxActionRunes):   "",
		strings.Repeat("a", MaxActionRunes+1): ClassActionTooLong,
	}
	for action, want := range cases {
		if got := FormRefusal(action); got != want {
			t.Errorf("FormRefusal(len %d) = %q, want %q", len(action), got, want)
		}
	}
}

func TestEveryRefusalClassHasASentence(t *testing.T) {
	for _, class := range []string{ClassTermsOverdue, ClassApprovalsOff, ClassInvalidAction, ClassActionTooLong, ClassAskUnavailable} {
		if Refusals[class] == "" {
			t.Errorf("no sentence for %q", class)
		}
	}
	if len(Answers) != 2 || Answers[VerdictAllowOnce] == "" || Answers[VerdictDenyOnce] == "" {
		t.Fatalf("answers %v", Answers)
	}
}
