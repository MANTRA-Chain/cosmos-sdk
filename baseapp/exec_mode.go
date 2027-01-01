package baseapp

import (
	"errors"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/mempool"
)

// ExecModePolicy describes the policy that BaseApp applies when executing a
// transaction for a given ExecMode.
//
// The transaction pipeline in RunTx is mode-agnostic mechanism: it decodes the
// tx, performs stateless validation, runs the ante handler, executes messages,
// runs the post handler and commits state. The ExecModePolicy table below is
// the policy layer that tells that mechanism what each mode wants. RunTxWithContext
// does not branch on the mode itself; it only consults the policy it is given.
//
// Context construction (state bucket selection, check/recheck/simulate flags and
// state isolation) stays in getContextForTx for now. The simulate flag passed to
// the ante/post handlers is likewise still derived from the mode directly in
// RunTxWithContext, because refactoring those handler interfaces is out of
// scope.
//
// Semantics of each transaction execution mode:
//
//	ExecModeCheck — "admit a new tx to the mempool" (ABCI CheckTx, type New)
//	  state:      checkState (uncommitted branch of the last committed state),
//	              IsCheckTx=true
//	  validation: stateless Msg.ValidateBasic runs
//	  ante:       runs with simulate=false
//	  messages:   NOT executed (handlers are only resolved)
//	  post:       runs with simulate=false
//	  mempool:    tx is inserted if ante succeeds
//	  commit:     no; ante writes land in checkState
//	  events:     ante events returned separately, not part of Result.Events
//
//	ExecModeReCheck — "re-admit a tx already in the mempool after Commit"
//	              (ABCI CheckTx, type Recheck)
//	  state:      checkState (same bucket as Check), IsCheckTx=true, IsReCheckTx=true
//	  validation: skipped; stateless checks already passed during ExecModeCheck
//	  ante:       runs with simulate=false
//	  messages:   NOT executed
//	  post:       runs with simulate=false
//	  mempool:    tx is removed if the ante handler fails
//	  commit:     no
//	  events:     same as ExecModeCheck
//
//	ExecModeSimulate — "estimate gas / dry-run against throwaway state"
//	  state:      checkState, but ctx is branched onto an isolated throwaway
//	              branch whose writes never reach checkState; IsCheckTx=true
//	  validation: stateless Msg.ValidateBasic runs
//	  ante:       runs with simulate=true
//	  messages:   executed
//	  post:       runs with simulate=true
//	  mempool:    untouched
//	  commit:     never; all state changes are discarded
//	  events:     ante events prepended to Result.Events
//
//	ExecModePrepareProposal — "verify a tx the proposer wants to include"
//	              (ABCI PrepareProposal)
//	  state:      prepareProposalState (throwaway branch, reset per round)
//	  validation: stateless Msg.ValidateBasic runs
//	  ante:       runs with simulate=false
//	  messages:   NOT executed
//	  post:       runs with simulate=false
//	  mempool:    untouched
//	  commit:     no
//
//	ExecModeProcessProposal — "verify a tx in a proposed block"
//	              (ABCI ProcessProposal)
//	  state:      processProposalState (throwaway branch, reset per round)
//	              otherwise identical to ExecModePrepareProposal.
//
//	ExecModeFinalize — "execute a tx in FinalizeBlock" (ABCI FinalizeBlock)
//	  state:      finalizeBlockState (committed at the end of the block)
//	  validation: stateless Msg.ValidateBasic runs
//	  block gas:  tx is rejected if block gas is exhausted, and block gas is
//	              consumed exactly once for the tx regardless of outcome
//	  ante:       runs with simulate=false
//	  messages:   executed
//	  post:       runs with simulate=false
//	  mempool:    tx is removed once ante succeeds
//	  commit:     on success, msg state changes are written back
//	  events:     ante events prepended to Result.Events
//
// ExecModeVoteExtension and ExecModeVerifyVoteExtension never execute
// transactions: they only tag contexts handed to vote-extension handlers, and
// RunTx rejects them.
// MempoolAction is a plain policy option describing what BaseApp should do
// with a tx in the mempool at a given point of the tx pipeline.
type MempoolAction uint8

const (
	// MempoolActionNone leaves the mempool untouched.
	MempoolActionNone MempoolAction = iota
	// MempoolActionInsert inserts the tx into the mempool (CheckTx).
	MempoolActionInsert
	// MempoolActionRemove removes the tx from the mempool.
	MempoolActionRemove
)

// ExecModePolicy describes the policy BaseApp applies to a transaction executed
// via RunTxWithContext. It is the mode-independent, plain-data description of
// what the mechanism should do.
type ExecModePolicy struct {
	// SkipStatelessChecks skips stateless validation (msg.ValidateBasic)
	// before the ante handler. Only enabled on recheck, since stateless checks
	// do not change across repeated checks of the same tx.
	SkipStatelessChecks bool

	// ExecuteMsgs runs the message handlers.
	ExecuteMsgs bool

	// EnforceBlockGas gates the tx on remaining block gas and consumes block
	// gas once for the tx (even if execution fails).
	EnforceBlockGas bool

	// CommitMsgs writes message state changes back on success.
	CommitMsgs bool

	// AttachAnteEvents prepends ante events to Result.Events.
	AttachAnteEvents bool

	// MempoolAfterAnte is the mempool action applied after the ante handler
	// succeeds (insert on Check, remove on Finalize).
	MempoolAfterAnte MempoolAction

	// MempoolOnAnteFailed is the mempool action applied when the ante handler
	// fails (remove on ReCheck so the tx leaves the mempool).
	MempoolOnAnteFailed MempoolAction
}

// execModePolicies is the single source of truth for how BaseApp treats each
// transaction execution mode.
var execModePolicies = map[sdk.ExecMode]ExecModePolicy{
	execModeCheck: {
		MempoolAfterAnte: MempoolActionInsert,
	},
	execModeReCheck: {
		SkipStatelessChecks: true,
		MempoolOnAnteFailed: MempoolActionRemove,
	},
	execModeSimulate: {
		ExecuteMsgs:      true,
		AttachAnteEvents: true,
	},
	execModePrepareProposal: {},
	execModeProcessProposal: {},
	execModeFinalize: {
		ExecuteMsgs:      true,
		EnforceBlockGas:  true,
		CommitMsgs:       true,
		AttachAnteEvents: true,
		MempoolAfterAnte: MempoolActionRemove,
	},
}

// ExecModePolicyFor returns the execution policy for a transaction execution
// mode, or an error if the mode is not valid for RunTx.
func ExecModePolicyFor(mode sdk.ExecMode) (ExecModePolicy, error) {
	policy, ok := execModePolicies[mode]
	if !ok {
		return ExecModePolicy{}, fmt.Errorf("unsupported exec mode for transaction execution: %d", mode)
	}
	return policy, nil
}

// execMempoolAction executes a mempool policy action for tx. An insert carries
// gasWanted, a removal carries reason.
func (app *BaseApp) execMempoolAction(action MempoolAction, ctx sdk.Context, tx sdk.Tx, gasWanted uint64, reason mempool.RemoveReason) error {
	switch action {
	case MempoolActionNone:
		return nil
	case MempoolActionInsert:
		return app.mempool.Insert(ctx, tx, mempool.InsertOption{GasWanted: gasWanted})
	case MempoolActionRemove:
		if err := mempool.RemoveWithReason(ctx, app.mempool, tx, reason); err != nil && !errors.Is(err, mempool.ErrTxNotFound) {
			return fmt.Errorf("failed to remove tx from mempool: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("unknown mempool action: %d", action)
	}
}
