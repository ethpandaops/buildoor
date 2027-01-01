package slot_results

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	eth2all "github.com/ethpandaops/go-eth2-client/spec/all"
	"github.com/ethpandaops/go-eth2-client/spec/phase0"
	"github.com/ethpandaops/go-eth2-client/spec/version"
	"github.com/sirupsen/logrus"

	"github.com/ethpandaops/buildoor/pkg/action_plan"
	"github.com/ethpandaops/buildoor/pkg/builder_keys"
	legacytypes "github.com/ethpandaops/buildoor/pkg/builderapi/legacy/types"
	"github.com/ethpandaops/buildoor/pkg/chain"
	"github.com/ethpandaops/buildoor/pkg/config"
	"github.com/ethpandaops/buildoor/pkg/db"
	"github.com/ethpandaops/buildoor/pkg/memstore"
	"github.com/ethpandaops/buildoor/pkg/p2p_bidder"
	"github.com/ethpandaops/buildoor/pkg/payload_bidder"
	"github.com/ethpandaops/buildoor/pkg/payload_builder"
	"github.com/ethpandaops/buildoor/pkg/rpc/beacon"
	"github.com/ethpandaops/buildoor/pkg/utils"
)

const (
	// updateFireInterval coalesces SSE update events per slot during bursts
	// (p2p interval bidding): the first attempt fires immediately, later ones
	// at most once per interval. The record itself always grows.
	updateFireInterval = time.Second

	// maxSlotCatchUp bounds how many missed slot ticks the baseline loop
	// processes after a stall or clock jump.
	maxSlotCatchUp = 4
)

// Tracker owns the per-slot outcome history and the artifact store. It is
// the single sink for build/bid/submission/reveal/inclusion signals — event
// subscriptions for the in-process services, direct recorder calls for the
// request-scoped Builder API handlers — and prunes both stores to their
// retention windows on epoch transitions.
type Tracker struct {
	cfg      *config.Config
	chainSvc chain.Service
	stateDB  *db.Database
	planSvc  *action_plan.PlanService

	builderSvc       *payload_builder.Service
	epbsSvc          *p2p_bidder.Service // may be nil pre-Gloas
	revealSvc        *payload_bidder.RevealService
	inclusionTracker *payload_bidder.InclusionTracker
	// registry resolves a recorded bid's on-chain builder index back to the
	// managed key that signed it. May be nil.
	registry *builder_keys.Registry

	store     *memstore.Store[phase0.Slot, *SlotResult]
	artifacts *ArtifactStore
	// kv reads back the full records of slots whose memory keeps only the
	// summary (see resident.go); nil without a state-db.
	kv *db.KVPersistence[phase0.Slot, *SlotResult]

	mu        sync.Mutex
	lastFired map[phase0.Slot]time.Time // update-event coalescing per slot
	// pending holds the latest result suppressed inside a slot's coalescing
	// window, awaiting a trailing flush so the FINAL state is always delivered.
	pending      map[phase0.Slot]*SlotResult
	flushPending map[phase0.Slot]bool // a trailing flush is already scheduled

	updates utils.Dispatcher[*SlotResult]

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	log    logrus.FieldLogger
}

// NewTracker creates the slot results tracker. stateDB must be non-nil (a
// disabled database is fine); epbsSvc and revealSvc may be nil when the Gloas
// fork is not scheduled.
func NewTracker(cfg *config.Config, chainSvc chain.Service, stateDB *db.Database,
	planSvc *action_plan.PlanService, builderSvc *payload_builder.Service,
	epbsSvc *p2p_bidder.Service, revealSvc *payload_bidder.RevealService,
	inclusionTracker *payload_bidder.InclusionTracker, registry *builder_keys.Registry,
	log logrus.FieldLogger) *Tracker {
	trackerLog := log.WithField("component", "slot-results")

	return &Tracker{
		cfg:              cfg,
		chainSvc:         chainSvc,
		stateDB:          stateDB,
		planSvc:          planSvc,
		builderSvc:       builderSvc,
		epbsSvc:          epbsSvc,
		revealSvc:        revealSvc,
		inclusionTracker: inclusionTracker,
		registry:         registry,
		store:            memstore.New[phase0.Slot, *SlotResult](),
		artifacts:        NewArtifactStore(stateDB, trackerLog),
		lastFired:        make(map[phase0.Slot]time.Time, 8),
		pending:          make(map[phase0.Slot]*SlotResult, 8),
		flushPending:     make(map[phase0.Slot]bool, 8),
		log:              trackerLog,
	}
}

// SetPersistence migrates any legacy won_blocks namespace into slot results,
// then attaches the kv_store persistence and rehydrates prior history.
func (t *Tracker) SetPersistence(ctx context.Context, stateDB *db.Database) {
	migrateWonBlocks(stateDB, t.chainSvc.GetChainSpec().SlotsPerEpoch, t.log)

	persistence := db.NewKVPersistence(stateDB, Namespace, ResultCodec{})
	t.store.SetPersistence(ctx, persistence, t.log)

	if stateDB.Enabled() {
		t.kv = persistence
		t.compactBefore(t.residentBefore(t.chainSvc.GetCurrentSlot()))
	}
}

// Start subscribes to all outcome sources and launches the tracker loop and
// the artifact writer.
func (t *Tracker) Start(ctx context.Context) error {
	t.ctx, t.cancel = context.WithCancel(ctx)

	t.artifacts.Start(t.ctx)

	// Authoritative outcome sources subscribe blocking: the tracker loop only
	// does in-memory clone-mutate-put work, so producers never stall
	// meaningfully, and history never silently loses events.
	buildSub := t.builderSvc.SubscribeBuildEvents(64, true)
	skippedSub := t.builderSvc.SubscribeBuildSkipped(16, true)
	epochSub := t.chainSvc.SubscribeEpochStats()

	var bidSub *utils.Subscription[*p2p_bidder.BidSubmissionEvent]
	if t.epbsSvc != nil {
		bidSub = t.epbsSvc.SubscribeBidSubmissions(64, true)
	}

	var revealSub *utils.Subscription[*payload_bidder.RevealResult]
	if t.revealSvc != nil {
		revealSub = t.revealSvc.SubscribeResults(16, true)
	}

	includedSub := t.inclusionTracker.SubscribeIncluded(16, true)
	payloadStatusSub := t.inclusionTracker.SubscribePayloadStatus(16, true)

	t.wg.Add(1)

	go t.run(buildSub, skippedSub, bidSub, revealSub, includedSub, payloadStatusSub, epochSub)

	t.log.Info("Slot results tracker started")

	return nil
}

// Stop terminates the tracker loop, drains the artifact writer and flushes
// the result store. Must be called before the state-db closes.
func (t *Tracker) Stop() {
	if t.cancel != nil {
		t.cancel()
	}

	t.wg.Wait()
	t.artifacts.Stop()
	t.store.Stop()

	t.log.Info("Slot results tracker stopped")
}

//nolint:gocyclo // single select loop over all outcome sources
func (t *Tracker) run(
	buildSub *utils.Subscription[payload_builder.BuildEvent],
	skippedSub *utils.Subscription[*payload_builder.BuildSkippedEvent],
	bidSub *utils.Subscription[*p2p_bidder.BidSubmissionEvent],
	revealSub *utils.Subscription[*payload_bidder.RevealResult],
	includedSub *utils.Subscription[*payload_bidder.PayloadIncludedEvent],
	payloadStatusSub *utils.Subscription[*payload_bidder.PayloadStatusEvent],
	epochSub *utils.Subscription[*chain.EpochStats],
) {
	defer t.wg.Done()
	defer buildSub.Unsubscribe()
	defer skippedSub.Unsubscribe()
	defer includedSub.Unsubscribe()
	defer payloadStatusSub.Unsubscribe()
	defer epochSub.Unsubscribe()

	// nil subscriptions must never fire in the select; use closed-nil-safe
	// channel indirection.
	var bidCh <-chan *p2p_bidder.BidSubmissionEvent
	if bidSub != nil {
		defer bidSub.Unsubscribe()
		bidCh = bidSub.Channel()
	}

	var revealCh <-chan *payload_bidder.RevealResult
	if revealSub != nil {
		defer revealSub.Unsubscribe()
		revealCh = revealSub.Channel()
	}

	// Slot clock for baseline materialization: makes "planned/active but
	// nothing happened" observable.
	lastTickedSlot := t.chainSvc.GetCurrentSlot()
	slotTimer := time.NewTimer(t.durationToNextSlot())

	defer slotTimer.Stop()

	for {
		select {
		case <-t.ctx.Done():
			return

		case event, ok := <-buildSub.Channel():
			if !ok {
				return
			}

			t.handleBuildEvent(event)

		case event, ok := <-skippedSub.Channel():
			if !ok {
				return
			}

			t.handleBuildSkipped(event)

		case event, ok := <-bidCh:
			if !ok {
				return
			}

			t.handleBidSubmission(event)

		case result, ok := <-revealCh:
			if !ok {
				return
			}

			t.handleRevealResult(result)

		case event, ok := <-includedSub.Channel():
			if !ok {
				return
			}

			t.handleIncluded(event)

		case event, ok := <-payloadStatusSub.Channel():
			if !ok {
				return
			}

			t.handlePayloadStatus(event)

		case epochStats, ok := <-epochSub.Channel():
			if !ok {
				return
			}

			t.pruneForEpoch(epochStats.Epoch)

		case <-slotTimer.C:
			currentSlot := t.chainSvc.GetCurrentSlot()

			// Bounded catch-up: a stall or clock jump must not generate
			// unbounded baseline history.
			firstSlot := lastTickedSlot + 1
			if currentSlot > firstSlot+maxSlotCatchUp {
				firstSlot = currentSlot - maxSlotCatchUp
			}

			for slot := firstSlot; slot <= currentSlot; slot++ {
				t.materializeBaseline(slot)
				t.finalizeWaitingBaseline(slot - 1)

				if slot > txPlanVerdictGraceSlots {
					t.finalizeStaleTxPlan(slot - txPlanVerdictGraceSlots)
				}
			}

			if currentSlot > lastTickedSlot {
				lastTickedSlot = currentSlot
			}

			slotTimer.Reset(t.durationToNextSlot())
		}
	}
}

// durationToNextSlot computes the wait until the next slot boundary,
// re-derived every tick so clock jumps self-correct.
func (t *Tracker) durationToNextSlot() time.Duration {
	nextSlotTime := t.chainSvc.SlotToTime(t.chainSvc.GetCurrentSlot() + 1)

	wait := time.Until(nextSlotTime)
	if wait < 10*time.Millisecond {
		wait = 10 * time.Millisecond
	}

	return wait
}

// materializeBaseline creates a baseline record at slot start for slots with
// an explicit plan or any effectively active service, so slots where nothing
// arrives afterwards (no attributes, no requests) remain explainable.
func (t *Tracker) materializeBaseline(slot phase0.Slot) {
	frozen := t.planSvc.Freeze(slot)
	if !frozen.Build.PlanInvolved {
		return
	}

	t.upsert(slot, func(result *SlotResult) {
		if result.Build != nil {
			return
		}

		if frozen.Build.Build {
			result.Build = &SlotBuild{Status: BuildStatusWaitingAttributes, At: time.Now()}
		} else {
			result.Build = &SlotBuild{
				Status:     BuildStatusSkipped,
				SkipReason: frozen.Build.SkipReason,
				At:         time.Now(),
			}
		}
	})
}

// finalizeWaitingBaseline flips a still-waiting baseline to no_attributes
// once its slot has passed.
func (t *Tracker) finalizeWaitingBaseline(slot phase0.Slot) {
	if existing, ok := t.store.Get(slot); !ok ||
		existing.Build == nil || existing.Build.Status != BuildStatusWaitingAttributes {
		return
	}

	t.upsert(slot, func(result *SlotResult) {
		if result.Build != nil && result.Build.Status == BuildStatusWaitingAttributes {
			result.Build.Status = BuildStatusNoAttributes
			result.Build.At = time.Now()
		}
	})
}

// handleBuildEvent records one build target event. The events of a target
// arrive in the order they happened (one stream), so the target exists
// before its builds report and a payload's record before its selection.
func (t *Tracker) handleBuildEvent(event payload_builder.BuildEvent) {
	switch e := event.(type) {
	case *payload_builder.BuildTargetEvent:
		t.handleTargetEvent(e)
	case *payload_builder.EngineBuildEvent:
		t.handleEngineBuild(e)
	case *payload_builder.TestingBuildEvent:
		t.handleTestingBuild(e)
	case *payload_builder.PayloadSelectedEvent:
		t.handleSelection(e)
	}
}

// findTarget returns the slot's target with the given seq (nil when the
// record holds none, e.g. its slot was pruned).
func findTarget(result *SlotResult, seq uint64) *BuildTarget {
	if result.Build == nil {
		return nil
	}

	for _, target := range result.Build.Targets {
		if target.Seq == seq {
			return target
		}
	}

	return nil
}

func (t *Tracker) handleTargetEvent(event *payload_builder.BuildTargetEvent) {
	t.upsert(event.Slot, func(result *SlotResult) {
		if result.Build == nil {
			result.Build = &SlotBuild{}
		}

		target := findTarget(result, event.Seq)

		switch event.Status {
		case payload_builder.TargetStatusStarted:
			if target != nil {
				return
			}

			target = &BuildTarget{
				Seq:               event.Seq,
				Candidate:         string(event.Candidate),
				Status:            TargetBuilding,
				Attributes:        attributesSnapshot(event.Attributes),
				TxSource:          event.TxSource,
				PayloadSource:     event.PayloadSource,
				TestingSkipReason: event.TestingSkipReason,
				StartedAt:         event.At,
				At:                event.At,
			}
			result.Build.Targets = append(result.Build.Targets, target)

		case payload_builder.TargetStatusNoPayload:
			if target == nil || target.Status == TargetSuperseded {
				return
			}

			target.Status = TargetNoPayload
			target.Error = event.Error
			target.At = event.At

		case payload_builder.TargetStatusSuperseded:
			if target == nil {
				return
			}

			target.Status = TargetSuperseded
			target.Error = event.Error
			target.At = event.At
		}

		result.Build.refreshStatus()
	})
}

func (t *Tracker) handleEngineBuild(event *payload_builder.EngineBuildEvent) {
	var record *PayloadRecord

	if event.Payload != nil {
		record = payloadRecord(event.Payload)
		record.Captured = t.capturePayload(event.Payload)
	}

	t.upsert(event.Slot, func(result *SlotResult) {
		target := findTarget(result, event.Seq)
		if target == nil {
			return
		}

		engine := &BuildRecord{
			Kind:      payload_builder.BuildKindEngine,
			Status:    event.Status,
			Error:     event.Error,
			StartedAt: event.StartedAt,
			At:        event.At,
		}

		if calls := event.Calls; calls != nil {
			engine.Calls = &EngineCalls{
				ForkchoiceStart: calls.ForkchoiceStart,
				ForkchoiceEnd:   calls.ForkchoiceEnd,
				GetPayloadStart: calls.GetPayloadStart,
				GetPayloadEnd:   calls.GetPayloadEnd,
			}
		}

		if record != nil {
			engine.PayloadHash = record.BlockHash
			addPayloadRecord(result, record)
		}

		target.Engine = engine
	})
}

func (t *Tracker) handleTestingBuild(event *payload_builder.TestingBuildEvent) {
	var record *PayloadRecord

	if event.Payload != nil {
		record = payloadRecord(event.Payload)
	}

	t.upsert(event.Slot, func(result *SlotResult) {
		target := findTarget(result, event.Seq)
		if target == nil {
			return
		}

		run := &BuildRecord{
			Kind:       payload_builder.BuildKindTesting,
			Run:        event.Run,
			Status:     event.Status,
			SkipReason: event.SkipReason,
			Error:      event.Error,
			Info:       event.Info,
			StartedAt:  event.StartedAt,
			At:         event.At,
		}

		if record != nil {
			run.PayloadHash = record.BlockHash
			addPayloadRecord(result, record)
		}

		for i, existing := range target.Testing {
			if existing.Run == event.Run {
				target.Testing[i] = run

				return
			}
		}

		target.Testing = append(target.Testing, run)
	})
}

func (t *Tracker) handleSelection(event *payload_builder.PayloadSelectedEvent) {
	hash := fmt.Sprintf("%#x", event.BlockHash)

	// The engine payload was captured with its build; a testing payload is
	// captured once it is selected (the runs nobody selected stay records).
	captured := event.Payload != nil && event.Build.IsTesting() && t.capturePayload(event.Payload)

	t.upsert(event.Slot, func(result *SlotResult) {
		target := findTarget(result, event.Seq)
		if target == nil || target.Status == TargetSuperseded {
			return
		}

		if captured {
			if existing := result.Payloads[hash]; existing != nil && !existing.Captured {
				record := *existing
				record.Captured = true
				result.Payloads[hash] = &record
			}
		}

		target.Selections = append(target.Selections, Selection{
			PayloadHash: hash,
			Build:       event.Build,
			Reason:      event.Reason,
			Fallback:    event.Fallback,
			At:          event.At,
		})
		target.Status = TargetSelected
		target.Error = ""
		target.At = event.At

		result.Build.refreshStatus()
	})
}

// addPayloadRecord adds a payload record (a block hash is recorded once).
func addPayloadRecord(result *SlotResult, record *PayloadRecord) {
	if result.Payloads == nil {
		result.Payloads = make(map[string]*PayloadRecord, 4)
	} else if _, ok := result.Payloads[record.BlockHash]; ok {
		return
	}

	result.Payloads[record.BlockHash] = record
}

// capturePayload stores the payload as an artifact, keyed by its block hash;
// false when capture is off or failed.
func (t *Tracker) capturePayload(payload *payload_builder.Payload) bool {
	if !t.cfg.SlotArtifactCaptureEnabled || payload.ExecutionPayload == nil || payload.Attributes == nil {
		return false
	}

	slot := payload.Attributes.ProposalSlot

	err := t.artifacts.StorePayload(slot, payload.ExecutionPayload.Version, payload.ExecutionPayload,
		PayloadArtifactMeta{
			BlockHash:       fmt.Sprintf("%#x", payload.BlockHash),
			Build:           payload.Build.Kind,
			Run:             payload.Build.Run,
			Candidate:       string(payload.Candidate),
			ParentBlockRoot: fmt.Sprintf("%#x", payload.Attributes.ParentBlockRoot),
			ParentBlockHash: fmt.Sprintf("%#x", payload.Attributes.ParentBlockHash),
			At:              payload.ReadyAt.UnixMilli(),
		})
	if err != nil {
		t.log.WithError(err).WithField("slot", slot).Warn("Failed to store payload artifact")

		return false
	}

	return true
}

// payloadRecord summarizes a built payload (list fields aggregated to
// counts).
func payloadRecord(payload *payload_builder.Payload) *PayloadRecord {
	record := &PayloadRecord{
		BlockHash:     fmt.Sprintf("%#x", payload.BlockHash),
		Build:         payload.Build,
		Candidate:     string(payload.Candidate),
		BlockValueWei: "0",
		FeeRecipient:  payload.FeeRecipient.Hex(),
		InclusionList: payload.InclusionList,
		BuiltAt:       payload.ReadyAt,
	}

	if payload.BlockValue != nil {
		record.BlockValueWei = payload.BlockValue.String()
	}

	if payload.BlobsBundle != nil {
		record.NumBlobs = len(payload.BlobsBundle.Commitments)
	}

	if ep := payload.ExecutionPayload; ep != nil {
		record.NumTransactions = len(ep.Transactions)
		record.BlockNumber = ep.BlockNumber
		record.ParentHash = fmt.Sprintf("%#x", ep.ParentHash)
		record.StateRoot = fmt.Sprintf("%#x", ep.StateRoot)
		record.ReceiptsRoot = fmt.Sprintf("%#x", ep.ReceiptsRoot)
		record.PrevRandao = fmt.Sprintf("%#x", ep.PrevRandao)
		record.Timestamp = ep.Timestamp
		record.GasLimit = ep.GasLimit
		record.GasUsed = ep.GasUsed
		record.ExtraData = fmt.Sprintf("%#x", ep.ExtraData)
		record.BlobGasUsed = ep.BlobGasUsed
		record.ExcessBlobGas = ep.ExcessBlobGas
		record.NumWithdrawals = len(ep.Withdrawals)

		if ep.BaseFeePerGas != nil {
			record.BaseFeePerGas = ep.BaseFeePerGas.Dec()
		}
	}

	if reqs := payload.ExecutionRequests; reqs != nil {
		record.NumExecutionRequests = len(reqs.Deposits) + len(reqs.Withdrawals) +
			len(reqs.Consolidations) + len(reqs.BuilderDeposits) + len(reqs.BuilderExits) +
			len(reqs.ValidatorPQRegistrations) + len(reqs.BuilderPQRegistrations)
	}

	return record
}

// attributesSnapshot reduces a payload_attributes event to the stored
// snapshot (list fields aggregated to counts).
func attributesSnapshot(attrs *beacon.PayloadAttributesEvent) *AttributesSnapshot {
	if attrs == nil {
		return nil
	}

	return &AttributesSnapshot{
		ProposerIndex:         uint64(attrs.ProposerIndex),
		ParentBlockRoot:       fmt.Sprintf("%#x", attrs.ParentBlockRoot),
		ParentBlockHash:       fmt.Sprintf("%#x", attrs.ParentBlockHash),
		ParentBlockNumber:     attrs.ParentBlockNumber,
		Timestamp:             attrs.Timestamp,
		PrevRandao:            fmt.Sprintf("%#x", attrs.PrevRandao),
		SuggestedFeeRecipient: attrs.SuggestedFeeRecipient.Hex(),
		ParentBeaconBlockRoot: fmt.Sprintf("%#x", attrs.ParentBeaconBlockRoot),
		TargetGasLimit:        attrs.TargetGasLimit,
		NumWithdrawals:        len(attrs.Withdrawals),
		NumInclusionListTxs:   len(attrs.InclusionListTransactions),
	}
}

// fillBidDetail copies the bid message properties onto the attempt (blob
// commitments aggregated to a count) and resolves which of our builder keys
// signed it.
func (t *Tracker) fillBidDetail(attempt *BidAttempt, signedBid *eth2all.SignedExecutionPayloadBid) {
	if signedBid == nil || signedBid.Message == nil {
		return
	}

	bid := signedBid.Message
	attempt.BlockHash = fmt.Sprintf("%#x", bid.BlockHash)
	attempt.ParentBlockHash = fmt.Sprintf("%#x", bid.ParentBlockHash)
	attempt.ParentBlockRoot = fmt.Sprintf("%#x", bid.ParentBlockRoot)
	attempt.PrevRandao = fmt.Sprintf("%#x", bid.PrevRandao)
	attempt.FeeRecipient = fmt.Sprintf("%#x", bid.FeeRecipient)
	attempt.GasLimit = bid.GasLimit
	attempt.BuilderIndex = uint64(bid.BuilderIndex)
	attempt.NumBlobCommitments = len(bid.BlobKZGCommitments)

	if t.registry != nil {
		if key := t.registry.ByBuilderIndex(uint64(bid.BuilderIndex)); key != nil {
			keyIndex := key.KeyIndex()
			attempt.KeyIndex = &keyIndex
		}
	}
}

func (t *Tracker) handleBuildSkipped(event *payload_builder.BuildSkippedEvent) {
	t.upsert(event.Slot, func(result *SlotResult) {
		if result.Build != nil && result.Build.Status != BuildStatusWaitingAttributes {
			return
		}

		result.Build = &SlotBuild{
			Status:     BuildStatusSkipped,
			SkipReason: event.Reason,
			At:         time.Now(),
		}
	})
}

func (t *Tracker) handleBidSubmission(event *p2p_bidder.BidSubmissionEvent) {
	attempt := BidAttempt{
		Transport:          string(payload_builder.BidTransportP2P),
		TotalValueGwei:     event.Value,
		CompetitorHighGwei: event.CompetitorHighGwei,
		Error:              event.Error,
		At:                 time.Now(),
	}

	t.fillBidDetail(&attempt, event.SignedBid)

	switch event.Status {
	case p2p_bidder.BidStatusSubmitted:
		attempt.Status = BidStatusSubmitted
	case p2p_bidder.BidStatusConstructed:
		attempt.Status = BidStatusConstructed
	case p2p_bidder.BidStatusFailed:
		attempt.Status = BidStatusFailed
	default:
		// Pre-construction skip (e.g. missing proposer preferences).
		attempt.Status = BidStatusSuppressed

		if attempt.Error == "" {
			attempt.Error = event.Warning
		}
	}

	if t.cfg.SlotArtifactCaptureEnabled && event.SignedBid != nil {
		idx, err := t.artifacts.StoreBid(event.Slot, event.SignedBid.Version, event.SignedBid,
			BidArtifactMeta{
				Transport:      string(payload_builder.BidTransportP2P),
				TotalValueGwei: event.Value,
				At:             time.Now().UnixMilli(),
			})
		if err != nil {
			t.log.WithError(err).WithField("slot", event.Slot).Warn("Failed to store bid artifact")

			if attempt.Error == "" {
				attempt.Error = err.Error()
			}
		} else {
			attempt.ArtifactIndex = &idx
		}
	}

	t.appendBid(event.Slot, attempt)
}

func (t *Tracker) handleRevealResult(result *payload_bidder.RevealResult) {
	attempt := RevealAttempt{
		Transport:  string(result.Transport),
		SkipReason: result.SkipReason,
		Error:      result.Error,
		Target:     result.Target,
		Attempt:    result.Attempt,
		At:         time.Now(),
	}

	if !result.CompletedAt.IsZero() {
		attempt.At = result.CompletedAt
	}

	if !result.StartedAt.IsZero() {
		startedAt := result.StartedAt
		attempt.StartedAt = &startedAt
	}

	switch {
	case result.Skipped && result.SkipReason == payload_bidder.RevealSkipReasonPlanDisabled:
		attempt.Status = RevealStatusSuppressed
	case result.Skipped:
		attempt.Status = RevealStatusSkipped
	case result.Success:
		attempt.Status = RevealStatusPublished
	default:
		attempt.Status = RevealStatusFailed
	}

	// The envelope artifact is the primary reveal's; target copies differ only
	// by their transform and must not overwrite it.
	if t.cfg.SlotArtifactCaptureEnabled && result.Envelope != nil && result.Target == "" {
		meta := EnvelopeArtifactMeta{}
		if message := result.Envelope.Message; message != nil && message.Payload != nil {
			meta.BlockHash = fmt.Sprintf("%#x", message.Payload.BlockHash)
		}

		if err := t.artifacts.StoreEnvelope(result.Slot, result.Envelope.Version,
			result.Envelope, meta); err != nil {
			t.log.WithError(err).WithField("slot", result.Slot).
				Warn("Failed to store envelope artifact")
		}
	}

	t.upsert(result.Slot, func(slotResult *SlotResult) {
		appendCapped(&slotResult.RevealAttempts, attempt, "reveal_attempts", slotResult)
	})
}

func (t *Tracker) handleIncluded(event *payload_bidder.PayloadIncludedEvent) {
	if event.WonBlock == nil {
		return
	}

	won := event.WonBlock

	slot := phase0.Slot(won.Slot)

	// Pre-Gloas the payload is embedded in the winning block, so inclusion IS
	// canonical; from Gloas on the verdict arrives with the follow-up block.
	payloadStatus := PayloadStatusCanonical
	if t.chainSvc.ActiveForkAtEpoch(t.chainSvc.GetEpochOfSlot(slot)) >= version.DataVersionGloas {
		payloadStatus = PayloadStatusPending
	}

	txPlan := txPlanResultFrom(event.Payload)

	t.upsert(slot, func(result *SlotResult) {
		if txPlan != nil {
			if early := result.TxPlan; early != nil && early.awaitingSeed {
				txPlan.adoptVerdict(early)
			}

			result.TxPlan = txPlan
		}

		result.Inclusion = &InclusionResult{
			Source:          won.Source,
			BlockHash:       won.BlockHash,
			NumTransactions: won.NumTransactions,
			NumPrivateTxs:   won.NumPrivateTxs,
			NumBlobs:        won.NumBlobs,
			ValueWei:        won.ValueWei,
			ValueETH:        won.ValueETH,
			Timestamp:       time.UnixMilli(won.Timestamp),
			PayloadStatus:   payloadStatus,
		}
	})
}

// txPlanResultFrom seeds the pending tx plan verdict of an included payload
// that was built from an explicit transaction list (nil otherwise).
func txPlanResultFrom(payload *payload_builder.Payload) *TxPlanResult {
	if payload == nil || payload.Local == nil || payload.Local.ExpectedHashes == nil {
		return nil
	}

	hashes := payload.Local.ExpectedHashes

	out := &TxPlanResult{
		TxSource:      payload.Local.TxSource,
		ExpectedCount: len(hashes),
		Status:        TxPlanPending,
		FirstMismatch: -1,
	}

	if len(hashes) > maxTxPlanHashes {
		hashes = hashes[:maxTxPlanHashes]
		out.Truncated = true
	}

	out.ExpectedHashes = append([]string(nil), hashes...)

	return out
}

// txPlanVerdictGraceSlots is how long a pending tx plan may wait for its EL
// check before the slot is recorded as not_included: past the inclusion
// tracker's reorg window, so a late verdict can no longer arrive.
const txPlanVerdictGraceSlots = 20

// finalizeStaleTxPlan records not_included for a slot whose plan is still
// pending once the grace window passed. A slot without a pending plan is
// never touched (no record is created).
func (t *Tracker) finalizeStaleTxPlan(slot phase0.Slot) {
	if existing, ok := t.store.Get(slot); !ok ||
		existing.TxPlan == nil || existing.TxPlan.Status != TxPlanPending {
		return
	}

	now := time.Now()

	t.upsert(slot, func(result *SlotResult) {
		if result.TxPlan == nil || result.TxPlan.Status != TxPlanPending {
			return
		}

		result.TxPlan.Status = TxPlanNotIncluded
		result.TxPlan.Detail = "the slot passed without the EL check completing"
		result.TxPlan.VerifiedAt = &now
	})
}

// RecordTxPlanCheck records the post-inclusion verdict of a slot's tx plan.
// The verifier only checks slots whose payload was built from an explicit
// list, but it can finish before this tracker processed the same inclusion
// event: a verdict without a seeded plan is kept for the seed to adopt.
func (t *Tracker) RecordTxPlanCheck(slot phase0.Slot, status TxPlanStatus, includedCount, firstMismatch int, detail string) {
	now := time.Now()

	t.upsert(slot, func(result *SlotResult) {
		if result.TxPlan == nil {
			result.TxPlan = &TxPlanResult{awaitingSeed: true}
		}

		result.TxPlan.Status = status
		result.TxPlan.IncludedCount = includedCount
		result.TxPlan.FirstMismatch = firstMismatch
		result.TxPlan.Detail = detail
		result.TxPlan.VerifiedAt = &now
	})
}

// handlePayloadStatus records the canonical verdict for a won slot's payload,
// derived from the canonical chain's ancestry. Reorg-revised verdicts simply
// overwrite the previous status (the event fires once per change).
func (t *Tracker) handlePayloadStatus(event *payload_bidder.PayloadStatusEvent) {
	t.upsert(event.Slot, func(result *SlotResult) {
		if result.Inclusion == nil {
			// A verdict without a recorded inclusion (e.g. record pruned or
			// created fresh by this upsert) has nothing to attach to.
			return
		}

		result.Inclusion.PayloadStatus = PayloadStatus(event.Verdict)
		result.Inclusion.PayloadCheckSlot = event.NextBlockSlot
	})
}

// RecordBuilderAPIBid records a Builder API bid outcome (implements the
// builderapi.SlotResultRecorder contract). The signed bid object, when
// non-nil, is captured as a bid artifact.
func (t *Tracker) RecordBuilderAPIBid(slot phase0.Slot, forkName string, signedBid any,
	totalValueGwei, executionPaymentGwei uint64, status, errMsg string) {
	attempt := BidAttempt{
		Status:               BidStatus(status),
		Transport:            string(payload_builder.BidTransportBuilderAPI),
		TotalValueGwei:       totalValueGwei,
		ExecutionPaymentGwei: executionPaymentGwei,
		Error:                errMsg,
		At:                   time.Now(),
	}

	// The epbs dialect serves Gloas+ bids with the full message; of the
	// legacy dialect's header bids the payload (block hash, parent, fee
	// recipient, gas limit) is recorded.
	switch signed := signedBid.(type) {
	case *eth2all.SignedExecutionPayloadBid:
		t.fillBidDetail(&attempt, signed)
	case *legacytypes.SignedBuilderBid:
		if signed != nil && signed.Message != nil && signed.Message.Header != nil {
			header := signed.Message.Header
			attempt.BlockHash = fmt.Sprintf("%#x", header.BlockHash)
			attempt.ParentBlockHash = fmt.Sprintf("%#x", header.ParentHash)
			attempt.FeeRecipient = fmt.Sprintf("%#x", header.FeeRecipient)
			attempt.GasLimit = header.GasLimit
			attempt.NumBlobCommitments = len(signed.Message.BlobKZGCommitments)
		}
	}

	marshaler, isMarshaler := signedBid.(sszMarshaler)
	if t.cfg.SlotArtifactCaptureEnabled && isMarshaler {
		fork, err := version.DataVersionFromString(forkName)
		if err != nil {
			fork = version.DataVersionUnknown
		}

		idx, err := t.artifacts.StoreBid(slot, fork, marshaler, BidArtifactMeta{
			Transport:            string(payload_builder.BidTransportBuilderAPI),
			TotalValueGwei:       totalValueGwei,
			ExecutionPaymentGwei: executionPaymentGwei,
			At:                   time.Now().UnixMilli(),
		})
		if err != nil {
			t.log.WithError(err).WithField("slot", slot).Warn("Failed to store bid artifact")

			if attempt.Error == "" {
				attempt.Error = err.Error()
			}
		} else {
			attempt.ArtifactIndex = &idx
		}
	}

	t.appendBid(slot, attempt)
}

// RecordBlockSubmission records a proposer block submission outcome
// (implements the builderapi.SlotResultRecorder contract).
func (t *Tracker) RecordBlockSubmission(slot phase0.Slot, dialect, status, errMsg string) {
	t.upsert(slot, func(result *SlotResult) {
		submission := BlockSubmission{
			Dialect: dialect,
			Status:  SubmissionStatus(status),
			Error:   errMsg,
			At:      time.Now(),
		}
		appendCapped(&result.BlockSubmissions, submission, "block_submissions", result)
	})
}

func (t *Tracker) appendBid(slot phase0.Slot, attempt BidAttempt) {
	t.upsert(slot, func(result *SlotResult) {
		appendCapped(&result.Bids, attempt, "bids", result)
	})
}

// appendCapped appends an attempt honoring the per-kind retention cap.
func appendCapped[T any](list *[]T, item T, kind string, result *SlotResult) {
	if len(*list) >= maxAttemptsPerKind {
		if result.DroppedAttempts == nil {
			result.DroppedAttempts = make(map[string]int, 3)
		}

		result.DroppedAttempts[kind]++

		return
	}

	*list = append(*list, item)
}

// upsert is the single mutation path: get-or-create the slot's record
// (stamping epoch/fork and freezing the applied plan on creation), apply the
// mutation on a clone, store it and fire the update dispatcher (coalesced).
func (t *Tracker) upsert(slot phase0.Slot, mutate func(*SlotResult)) {
	t.mu.Lock()
	defer t.mu.Unlock()

	var result *SlotResult
	if existing, ok := t.store.Get(slot); ok {
		full, ok := t.full(slot, existing)
		if !ok {
			// Mutating the summary would persist it over the full record.
			return
		}

		result = full.Clone()
	} else {
		frozen := t.planSvc.Freeze(slot)
		result = &SlotResult{
			Slot:        slot,
			Epoch:       uint64(t.chainSvc.GetEpochOfSlot(slot)),
			Fork:        frozen.Fork,
			AppliedPlan: frozen,
		}
	}

	mutate(result)
	result.UpdatedAt = time.Now()

	t.store.Put(slot, result)
	t.fireUpdate(slot, result)
}

// fireUpdate emits the updated record to subscribers, coalescing bursts per
// slot with BOTH edges: the first update in a window fires immediately, and
// the latest update suppressed inside the window is flushed once the window
// closes. Without the trailing flush a burst's final state (e.g. "included")
// would be dropped and the UI would sit on a stale record until a manual
// refetch. Callers must hold t.mu.
func (t *Tracker) fireUpdate(slot phase0.Slot, result *SlotResult) {
	now := time.Now()

	if last, ok := t.lastFired[slot]; ok && now.Sub(last) < updateFireInterval {
		// Inside the window: remember the latest state and make sure a trailing
		// flush is scheduled for when the window closes.
		t.pending[slot] = result.Clone()

		if !t.flushPending[slot] {
			t.flushPending[slot] = true
			delay := updateFireInterval - now.Sub(last)

			time.AfterFunc(delay, func() { t.flushTrailing(slot) })
		}

		return
	}

	t.lastFired[slot] = now
	delete(t.pending, slot)

	t.pruneCoalescing(slot)

	t.updates.Fire(result.Clone())
}

// flushTrailing emits the latest result suppressed during a slot's coalescing
// window, so the final state is always delivered. Runs from a timer goroutine.
func (t *Tracker) flushTrailing(slot phase0.Slot) {
	t.mu.Lock()

	delete(t.flushPending, slot)

	result, ok := t.pending[slot]
	if !ok || (t.ctx != nil && t.ctx.Err() != nil) {
		t.mu.Unlock()
		return
	}

	delete(t.pending, slot)
	t.lastFired[slot] = time.Now()
	t.mu.Unlock()

	// result is already a clone; fire outside the lock is unnecessary but
	// harmless, and keeps parity with the non-blocking dispatcher.
	t.updates.Fire(result)
}

// pruneCoalescing bounds the per-slot coalescing maps. Callers must hold t.mu.
func (t *Tracker) pruneCoalescing(slot phase0.Slot) {
	if len(t.lastFired) <= 64 {
		return
	}

	for firedSlot := range t.lastFired {
		if firedSlot+64 < slot {
			delete(t.lastFired, firedSlot)
			delete(t.pending, firedSlot)
		}
	}
}

// Get returns a deep copy of the slot's result, or nil when none exists.
func (t *Tracker) Get(slot phase0.Slot) *SlotResult {
	result, ok := t.store.Get(slot)
	if !ok {
		return nil
	}

	full, _ := t.full(slot, result)

	return full.Clone()
}

// GetRange returns deep copies of all results within [minSlot, maxSlot],
// slot-ascending.
func (t *Tracker) GetRange(minSlot, maxSlot phase0.Slot) []*SlotResult {
	entries := t.store.Entries()
	results := make([]*SlotResult, 0, len(entries))

	for slot, result := range entries {
		if slot >= minSlot && slot <= maxSlot {
			full, _ := t.full(slot, result)
			results = append(results, full.Clone())
		}
	}

	sort.Slice(results, func(i, j int) bool { return results[i].Slot < results[j].Slot })

	return results
}

// GetSummaries returns the summaries (SlotResult.Summary) of all results
// within [minSlot, maxSlot], slot-ascending, without reading full records
// back from the state-db.
func (t *Tracker) GetSummaries(minSlot, maxSlot phase0.Slot) []*SlotResult {
	entries := t.store.Entries()
	results := make([]*SlotResult, 0, len(entries))

	for slot, result := range entries {
		if slot >= minSlot && slot <= maxSlot {
			results = append(results, result.Summary())
		}
	}

	sort.Slice(results, func(i, j int) bool { return results[i].Slot < results[j].Slot })

	return results
}

// GetWonBlocks returns the included-slot view in the legacy Bids Won wire
// shape: slot-descending, offset/limit paginated, with the total count of
// included slots. History length follows the result retention window.
func (t *Tracker) GetWonBlocks(offset, limit int) ([]*payload_bidder.WonBlock, int) {
	entries := t.store.Entries()
	included := make([]*SlotResult, 0, len(entries))

	for _, result := range entries {
		if result.Inclusion != nil {
			included = append(included, result)
		}
	}

	sort.Slice(included, func(i, j int) bool { return included[i].Slot > included[j].Slot })

	total := len(included)
	if offset < 0 {
		offset = 0
	}

	if offset >= total {
		return []*payload_bidder.WonBlock{}, total
	}

	end := total
	if limit > 0 && offset+limit < end {
		end = offset + limit
	}

	wonBlocks := make([]*payload_bidder.WonBlock, 0, end-offset)
	for _, result := range included[offset:end] {
		wonBlocks = append(wonBlocks, &payload_bidder.WonBlock{
			Source:          result.Inclusion.Source,
			Slot:            uint64(result.Slot),
			BlockHash:       result.Inclusion.BlockHash,
			NumTransactions: result.Inclusion.NumTransactions,
			NumPrivateTxs:   result.Inclusion.NumPrivateTxs,
			NumBlobs:        result.Inclusion.NumBlobs,
			ValueWei:        result.Inclusion.ValueWei,
			ValueETH:        result.Inclusion.ValueETH,
			Timestamp:       result.Inclusion.Timestamp.UnixMilli(),
		})
	}

	return wonBlocks, total
}

// Artifacts exposes the artifact store (WebUI artifact endpoints).
func (t *Tracker) Artifacts() *ArtifactStore {
	return t.artifacts
}

// SubscribeUpdates subscribes to slot result updates (non-blocking delivery;
// intended for the SSE bridge — the REST range endpoints are the source of
// truth).
func (t *Tracker) SubscribeUpdates(capacity int) *utils.Subscription[*SlotResult] {
	return t.updates.Subscribe(capacity, false)
}

// pruneForEpoch drops result summaries and artifacts outside their (separate)
// retention windows.
func (t *Tracker) pruneForEpoch(epoch phase0.Epoch) {
	slotsPerEpoch := t.chainSvc.GetChainSpec().SlotsPerEpoch

	if retention := t.cfg.SlotResultRetentionEpochs; retention > 0 && uint64(epoch) > retention {
		cutoff := phase0.Slot((uint64(epoch) - retention) * slotsPerEpoch)

		pruned := t.store.Prune(func(slot phase0.Slot) bool { return slot < cutoff })
		if pruned > 0 {
			t.log.WithFields(logrus.Fields{
				"epoch":  epoch,
				"cutoff": cutoff,
				"pruned": pruned,
			}).Debug("Pruned slot results")
		}

		t.mu.Lock()
		for slot := range t.lastFired {
			if slot < cutoff {
				delete(t.lastFired, slot)
			}
		}
		t.mu.Unlock()
	}

	if retention := t.cfg.SlotArtifactRetentionEpochs; retention > 0 && uint64(epoch) > retention {
		cutoff := phase0.Slot((uint64(epoch) - retention) * slotsPerEpoch)
		t.artifacts.PruneBefore(cutoff)
	}

	t.compactBefore(t.residentBefore(phase0.Slot(uint64(epoch) * slotsPerEpoch)))
}
