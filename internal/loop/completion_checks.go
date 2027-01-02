package loop

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/BackendStack21/odek/internal/session"
)

// recordPlanCheckResult consumes engine outcomes, never claims inside tool
// output. Conflicting tool effects execute in transcript order, so a later
// mutation invalidates an earlier check in the same batch.
func (e *Engine) recordPlanCheckResult(epoch uint64, tc session.ToolCall, callID string, failed bool) {
	if e.planStore == nil || tc.Function.Name == "plan" {
		return
	}
	if e.planStore.MatchesCheck(tc.Function.Name, tc.Function.Arguments) {
		if failed {
			// Failed verification may itself leave partial effects. Earlier
			// checks cannot establish the state after that failure.
			e.planStore.InvalidateChecks()
		} else {
			fx := e.executionEffects(tc)
			mutatingShell := (tc.Function.Name == "shell" || tc.Function.Name == "terminal") && shellEffectOf(tc.Function.Arguments) == shellChanges
			if len(fx.writes) > 0 || mutatingShell {
				e.planStore.InvalidateChecks()
				epoch = e.planStore.CheckEpoch()
			}
		}
		if e.planStore.CheckEpoch() == epoch {
			e.planStore.RecordCheckOutcome(epoch, tc.Function.Name, tc.Function.Arguments, callID, failed)
			return
		}
	}
	fx := e.executionEffects(tc)
	if fx.unknown || len(fx.writes) > 0 {
		// A failure may leave partial effects. Invalidate conservatively even
		// when a command failed or its effects cannot be described precisely.
		e.planStore.InvalidateChecks()
	}
}

func (e *Engine) recordPlanCheckDenied(epoch uint64, tc session.ToolCall, callID string) {
	if e.planStore == nil || tc.Function.Name == "plan" {
		return
	}
	// Environment denial: the engine observed the approval gate refuse to
	// run the call. The check is blocked, not failed — retrying it cannot
	// succeed until the environment changes. Callers pass only engine-observed
	// denials; output text is never consulted.
	if e.planStore.MatchesCheck(tc.Function.Name, tc.Function.Arguments) {
		e.planStore.RecordCheckDenied(epoch, tc.Function.Name, tc.Function.Arguments, callID)
	}
}

func (e *Engine) pendingPlanChecks() []string {
	if e == nil || e.planStore == nil {
		return nil
	}
	return e.planStore.PendingChecks()
}

// pendingDeclaredChecks returns unpassed checks declared in this run.
func (e *Engine) pendingDeclaredChecks() []string {
	if e == nil || e.planStore == nil {
		return nil
	}
	declared, _ := e.planStore.pendingChecksByProvenance()
	return declared
}

// pendingRestoredChecks returns unpassed checks restored from a persisted
// plan.
func (e *Engine) pendingRestoredChecks() []string {
	if e == nil || e.planStore == nil {
		return nil
	}
	_, restored := e.planStore.pendingChecksByProvenance()
	return restored
}

// appendCheckNotice keeps the bounded completion nudge from becoming an
// endless retry loop while making missing evidence explicit in the final
// persisted answer. Only bounded identifiers are included, never commands.
func (e *Engine) appendCheckNotice(answer string) string {
	pending := e.pendingPlanChecks()
	if len(pending) == 0 {
		return answer
	}
	shown := pending
	if len(shown) > 8 {
		shown = shown[:8]
	}
	labels := make([]string, len(shown))
	for i, id := range shown {
		labels[i] = strconv.QuoteToASCII(id)
	}
	notice := fmt.Sprintf("\n\n[odek verification incomplete: %d declared acceptance check(s) have no current passing evidence: %s", len(pending), strings.Join(labels, ", "))
	if len(pending) > len(shown) {
		notice += ", …"
	}
	return answer + notice + ". Task completion is not verified.]"
}
