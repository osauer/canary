// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"testing"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A review stage that fails after the review's broker session ended is
// refused as a changed session, whatever the closing connection reported; on
// a session that is still the review's, the stage's own refusal stands.
func TestPreviewStageFailureOnALostSessionNamesTheSession(t *testing.T) {
	s := &Server{}
	stage := fmt.Errorf("%w: exact contract resolution failed: %v", ErrTradingDisabled, ibkrlib.ErrIBKRUnavailable)

	lost := &orderPreviewRun{previewAuthority: &orderPreviewBrokerAuthority{}}
	got := failureOf(s.previewLostSession(lost, stage))
	if got.Reason != previewBrokerSessionChangedCode {
		t.Fatalf("reason %q, message %q; want %s", got.Reason, got.Message, previewBrokerSessionChangedCode)
	}

	unbound := &orderPreviewRun{}
	if kept := s.previewLostSession(unbound, stage); kept != stage {
		t.Fatalf("a review without a session binding changed its refusal: %v", kept)
	}
	if s.previewLostSession(lost, nil) != nil {
		t.Fatal("no failure became a refusal")
	}
}
