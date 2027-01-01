package chain

import (
	"context"
	"fmt"

	eth2client "github.com/ethpandaops/go-eth2-client"
	"github.com/ethpandaops/go-eth2-client/api"
	"github.com/ethpandaops/go-eth2-client/spec/all"
	"github.com/ethpandaops/go-eth2-client/spec/electra"
	"github.com/ethpandaops/go-eth2-client/spec/gloas"
	"github.com/ethpandaops/go-eth2-client/spec/phase0"
	"github.com/ethpandaops/go-eth2-client/spec/version"
)

// EpochStats holds cached statistics for an epoch computed from beacon state.
type EpochStats struct {
	Version        version.DataVersion
	Epoch          phase0.Epoch
	FinalizedEpoch phase0.Epoch
	StateSlot      phase0.Slot

	// Validator data
	ActiveValidators  uint64
	ValidatorCount    uint64
	ActiveIndices     []phase0.ValidatorIndex
	EffectiveBalances []uint32 // Effective balance in full ETH units

	// Builder data (for lifecycle management, Gloas only).
	// Populated (possibly empty) for any Gloas+ state; nil for pre-Gloas epochs.
	Builders []*BuilderInfo

	// Total active effective balance (gwei). Used to estimate the activation-exit
	// churn limit for pending-deposit processing (early-onboarding timing).
	TotalActiveBalance uint64

	// Pending-deposit queue data (Electra+). Used to time the pre-Gloas early
	// onboarding deposit so it is still queued at the fork boundary.
	PendingDeposits           []PendingDepositInfo
	DepositBalanceToConsume   uint64 // gwei
	Eth1DepositIndex          uint64
	DepositRequestsStartIndex uint64

	// Pre-computed duties
	RandaoMix      phase0.Hash32
	NextRandaoMix  phase0.Hash32
	ProposerDuties []phase0.ValidatorIndex // [slot_index] -> validator index
	// NextProposerDuties are the following epoch's proposers from the same
	// lookahead (empty when the state does not carry them).
	NextProposerDuties []phase0.ValidatorIndex
	AttesterDuties     [][][]ActiveIndiceIndex // [slot_index][committee_index][member] -> active indice index
	PtcDuties          [][]ActiveIndiceIndex   // [slot_index][ptc_member] -> active indice index (Gloas only)
}

// PendingDepositInfo is a single entry of the beacon state's pending_deposits queue,
// reduced to the fields needed to model Electra deposit-queue draining and to
// identify our own (early-onboarding) deposit after a restart.
type PendingDepositInfo struct {
	Pubkey  phase0.BLSPubKey
	Amount  uint64 // gwei
	Slot    phase0.Slot
	NoChurn bool // deposit for an exited validator: postponed or applied without consuming churn
}

// BuilderInfo represents information about a builder from the beacon state.
type BuilderInfo struct {
	Index             uint64
	Pubkey            phase0.BLSPubKey
	Balance           uint64
	Active            bool
	DepositEpoch      uint64
	WithdrawableEpoch uint64
	PendingPayments   uint64 // Sum of pending payments from BuilderPendingPayments in state
}

// fetchEpochStats fetches the beacon state (go-eth2-client's fork-agnostic
// state, decoded through its dynamic-ssz views) and computes epoch
// statistics.
func (s *service) fetchEpochStats(
	ctx context.Context,
	stateID string,
	epoch phase0.Epoch,
) (*EpochStats, error) {
	provider, ok := s.clClient.GetRawClient().(eth2client.BeaconStateProvider)
	if !ok {
		return nil, fmt.Errorf("client does not support beacon state provider")
	}

	resp, err := provider.AgnosticBeaconState(ctx, &api.BeaconStateOpts{
		State: stateID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get beacon state: %w", err)
	}

	if resp.Data == nil {
		return nil, fmt.Errorf("beacon state response is nil")
	}

	s.publishProposerPubkeys(lookaheadPubkeys(resp.Data))

	return s.computeEpochStats(resp.Data, epoch)
}

// lookaheadPubkeys maps the state's proposer lookahead to the proposers'
// pubkeys.
func lookaheadPubkeys(state *all.BeaconState) map[phase0.ValidatorIndex]phase0.BLSPubKey {
	pubkeys := make(map[phase0.ValidatorIndex]phase0.BLSPubKey, len(state.ProposerLookahead))

	for _, index := range state.ProposerLookahead {
		if uint64(index) < uint64(len(state.Validators)) && state.Validators[index] != nil {
			pubkeys[index] = phase0.BLSPubKey(state.Validators[index].PublicKey)
		}
	}

	return pubkeys
}

// publishProposerPubkeys replaces the known proposer pubkeys (the latest
// state's proposer lookahead). The published map is never written
// afterwards: every state builds its own.
func (s *service) publishProposerPubkeys(pubkeys map[phase0.ValidatorIndex]phase0.BLSPubKey) {
	s.cacheMu.Lock()
	s.proposerPubkeys = pubkeys
	s.cacheMu.Unlock()
}

// computeEpochStats extracts relevant statistics from the beacon state and computes duties.
func (s *service) computeEpochStats(state *all.BeaconState, epoch phase0.Epoch) (*EpochStats, error) {
	stats := &EpochStats{
		Version:   state.Version,
		Epoch:     epoch,
		StateSlot: state.Slot,
	}

	if state.FinalizedCheckpoint != nil {
		stats.FinalizedEpoch = state.FinalizedCheckpoint.Epoch
	}

	// Build active indices and effective balances
	validators := state.Validators
	stats.ValidatorCount = uint64(len(validators))
	stats.ActiveIndices = make([]phase0.ValidatorIndex, 0, len(validators))
	stats.EffectiveBalances = make([]uint32, 0, len(validators))

	var totalActiveBalance phase0.Gwei

	for i, validator := range validators {
		if validator != nil && isActiveValidator(validator, epoch) {
			stats.ActiveIndices = append(stats.ActiveIndices, phase0.ValidatorIndex(i))
			stats.EffectiveBalances = append(stats.EffectiveBalances, uint32(validator.EffectiveBalance/EtherGweiFactor))
			totalActiveBalance += validator.EffectiveBalance
		}
	}

	stats.ActiveValidators = uint64(len(stats.ActiveIndices))
	stats.TotalActiveBalance = uint64(totalActiveBalance)

	// Create DutyState for duty calculations
	randaoMixes := state.RANDAOMixes
	dutyState := &DutyState{
		GetRandaoMixes: func() []phase0.Root {
			return randaoMixes
		},
		GetActiveCount: func() uint64 {
			return stats.ActiveValidators
		},
		GetEffectiveBalance: func(index ActiveIndiceIndex) phase0.Gwei {
			return phase0.Gwei(stats.EffectiveBalances[index]) * EtherGweiFactor
		},
	}

	// Extract proposer duties from state lookahead (Fulu+ only).
	// Proposer selection depends on parent epoch effective balances which are not
	// available in the post-transition state, so we rely on the pre-computed lookahead.
	firstSlot := phase0.Slot(uint64(epoch) * s.chainSpec.SlotsPerEpoch)

	if len(state.ProposerLookahead) > 0 {
		stats.ProposerDuties = state.ProposerLookahead[:s.chainSpec.SlotsPerEpoch]

		if uint64(len(state.ProposerLookahead)) >= 2*s.chainSpec.SlotsPerEpoch {
			stats.NextProposerDuties = state.ProposerLookahead[s.chainSpec.SlotsPerEpoch : 2*s.chainSpec.SlotsPerEpoch]
		}
	}

	// Compute attester duties
	attesterDuties, err := getAttesterDuties(s.chainSpec, dutyState, epoch)
	if err != nil {
		s.log.WithError(err).WithField("epoch", epoch).Warn("Failed to compute attester duties")
	}

	stats.AttesterDuties = attesterDuties

	// Compute PTC duties (Gloas only)
	if state.Version >= version.DataVersionGloas && s.chainSpec.PtcSize > 0 && attesterDuties != nil {
		stats.PtcDuties = make([][]ActiveIndiceIndex, s.chainSpec.SlotsPerEpoch)

		for slotIndex := uint64(0); slotIndex < s.chainSpec.SlotsPerEpoch; slotIndex++ {
			slot := firstSlot + phase0.Slot(slotIndex)

			ptc, ptcErr := getPtcDuties(s.chainSpec, dutyState, attesterDuties[slotIndex], slot)
			if ptcErr != nil {
				s.log.WithError(ptcErr).WithField("slot", slot).Warn("Failed to compute PTC duties")
			}

			stats.PtcDuties[slotIndex] = ptc
		}
	}

	// Store cached RandaoMix values
	if dutyState.RandaoMix != nil {
		stats.RandaoMix = *dutyState.RandaoMix
	}

	if dutyState.NextRandaoMix != nil {
		stats.NextRandaoMix = *dutyState.NextRandaoMix
	}

	if state.Version >= version.DataVersionGloas {
		stats.Builders = extractBuilders(state.Builders)

		// Sum pending payments per builder from state
		applyPendingPayments(stats.Builders, state.BuilderPendingPayments)
	}

	// Pending-deposit queue is available from Electra onwards. It is used to time
	// the pre-Gloas early-onboarding deposit, so we only need it before Gloas.
	if state.Version >= version.DataVersionElectra {
		stats.DepositBalanceToConsume = uint64(state.DepositBalanceToConsume)
		stats.Eth1DepositIndex = state.ETH1DepositIndex
		stats.DepositRequestsStartIndex = state.DepositRequestsStartIndex
		stats.PendingDeposits = extractPendingDeposits(state.PendingDeposits, validators)
	}

	return stats, nil
}

// extractPendingDeposits reduces the beacon state's pending_deposits queue to the
// fields needed to model Electra deposit-queue draining. Deposits for exited
// validators are flagged: process_pending_deposits postpones them (or applies them
// once withdrawn) without consuming churn.
func extractPendingDeposits(deposits []*electra.PendingDeposit, validators []*all.Validator) []PendingDepositInfo {
	if len(deposits) == 0 {
		return nil
	}

	queued := make(map[phase0.BLSPubKey]bool, len(deposits))
	for _, deposit := range deposits {
		if deposit != nil {
			queued[deposit.Pubkey] = false
		}
	}

	for _, validator := range validators {
		if validator == nil || uint64(validator.ExitEpoch) == FarFutureEpoch {
			continue
		}

		pubkey := phase0.BLSPubKey(validator.PublicKey)
		if _, ok := queued[pubkey]; ok {
			queued[pubkey] = true
		}
	}

	result := make([]PendingDepositInfo, 0, len(deposits))
	for _, deposit := range deposits {
		if deposit == nil {
			continue
		}

		result = append(result, PendingDepositInfo{
			Pubkey:  deposit.Pubkey,
			Amount:  uint64(deposit.Amount),
			Slot:    deposit.Slot,
			NoChurn: queued[deposit.Pubkey],
		})
	}

	return result
}

// isActiveValidator checks if a validator is active at the given epoch.
func isActiveValidator(validator *all.Validator, epoch phase0.Epoch) bool {
	return validator.ActivationEpoch <= epoch && epoch < validator.ExitEpoch
}

// extractBuilders extracts builder information from the beacon state.
func extractBuilders(builders []*all.Builder) []*BuilderInfo {
	if builders == nil {
		return nil
	}

	result := make([]*BuilderInfo, len(builders))
	for i, builder := range builders {
		result[i] = builderToInfo(uint64(i), builder)
	}

	return result
}

// builderToInfo converts a state builder to BuilderInfo.
func builderToInfo(index uint64, builder *all.Builder) *BuilderInfo {
	if builder == nil {
		return &BuilderInfo{Index: index}
	}

	info := &BuilderInfo{
		Index:             index,
		Pubkey:            phase0.BLSPubKey(builder.PublicKey),
		Balance:           uint64(builder.Balance),
		DepositEpoch:      uint64(builder.DepositEpoch),
		WithdrawableEpoch: uint64(builder.WithdrawableEpoch),
	}

	// Determine if active (not yet exited)
	info.Active = info.WithdrawableEpoch == FarFutureEpoch

	return info
}

// applyPendingPayments sums pending payment amounts from the beacon state per builder.
func applyPendingPayments(builders []*BuilderInfo, payments []*gloas.BuilderPendingPayment) {
	if len(payments) == 0 || len(builders) == 0 {
		return
	}

	for _, payment := range payments {
		if payment == nil || payment.Withdrawal == nil || payment.Withdrawal.Amount == 0 {
			continue
		}

		idx := uint64(payment.Withdrawal.BuilderIndex)
		if idx >= uint64(len(builders)) {
			continue
		}

		builders[idx].PendingPayments += uint64(payment.Withdrawal.Amount)
	}
}
