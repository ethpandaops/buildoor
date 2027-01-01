package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	mathbits "math/bits"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	eth2all "github.com/ethpandaops/go-eth2-client/spec/all"
	"github.com/ethpandaops/go-eth2-client/spec/phase0"
	"github.com/ethpandaops/go-eth2-client/spec/version"

	"github.com/ethpandaops/buildoor/pkg/action_plan"
	"github.com/ethpandaops/buildoor/pkg/builder_keys"
	"github.com/ethpandaops/buildoor/pkg/builderapi"
	"github.com/ethpandaops/buildoor/pkg/chain"
	"github.com/ethpandaops/buildoor/pkg/lifecycle"
	"github.com/ethpandaops/buildoor/pkg/p2p_bidder"
	"github.com/ethpandaops/buildoor/pkg/payload_bidder"
	"github.com/ethpandaops/buildoor/pkg/payload_builder"
	"github.com/ethpandaops/buildoor/pkg/rpc/beacon"
	"github.com/ethpandaops/buildoor/pkg/slot_results"
	"github.com/ethpandaops/buildoor/pkg/tx_plan_verifier"
	txpoolrpc "github.com/ethpandaops/buildoor/pkg/txpool/rpc"
	"github.com/ethpandaops/buildoor/pkg/utils"
)

// EventType represents the type of event being streamed.
type EventType string

const (
	EventTypeConfig                      EventType = "config"
	EventTypeStatus                      EventType = "status"
	EventTypeSlotStart                   EventType = "slot_start"
	EventTypePayloadAttributes           EventType = "payload_attributes"
	EventTypeBuildTarget                 EventType = "build_target"
	EventTypeEngineBuild                 EventType = "engine_build"
	EventTypeTestingBuild                EventType = "testing_build"
	EventTypePayloadSelected             EventType = "payload_selected"
	EventTypeBidSubmitted                EventType = "bid_submitted"
	EventTypeHeadReceived                EventType = "head_received"
	EventTypeReveal                      EventType = "reveal"
	EventTypeBidEvent                    EventType = "bid_event"
	EventTypeStats                       EventType = "stats"
	EventTypeSlotState                   EventType = "slot_state"
	EventTypePayloadAvailable            EventType = "payload_available"
	EventTypeBuilderInfo                 EventType = "builder_info"
	EventTypeBuilderKeys                 EventType = "builder_keys"
	EventTypeHeadVotes                   EventType = "head_votes"
	EventTypeVoteCoverage                EventType = "vote_coverage"
	EventTypeRevealStarted               EventType = "reveal_started"
	EventTypeBlockDetail                 EventType = "block_detail"
	EventTypeBidWon                      EventType = "bid_won"
	EventTypeBuilderAPIGetHeaderRcvd     EventType = "builder_api_get_header_received"
	EventTypeBuilderAPIGetHeaderDlvd     EventType = "builder_api_get_header_delivered"
	EventTypeBuilderAPISubmitBlindedRcvd EventType = "builder_api_submit_blinded_received"
	EventTypeBuilderAPISubmitBlindedDlvd EventType = "builder_api_submit_blinded_delivered"
	EventTypeBuilderAPIGetBidRcvd        EventType = "builder_api_get_bid_received"
	EventTypeBuilderAPIGetBidDlvd        EventType = "builder_api_get_bid_delivered"
	EventTypeBuilderAPISubmitBlockRcvd   EventType = "builder_api_submit_block_received"
	EventTypeBuilderAPISubmitBlockDlvd   EventType = "builder_api_submit_block_delivered"
	EventTypeServiceStatus               EventType = "service_status"
	EventTypeTxPoolStats                 EventType = "txpool_stats"
	EventTypeNextBlock                   EventType = "next_block"
	EventTypeLocalBuildStatus            EventType = "local_build_status"
	EventTypeActionPlanUpdated           EventType = "action_plan_updated"
	EventTypeActionPlanRulesUpdated      EventType = "action_plan_rules_updated"
	EventTypeSlotResultUpdated           EventType = "slot_result_updated"
	EventTypeLifecycle                   EventType = "lifecycle"
	EventTypeBidIncluded                 EventType = "bid_included"
)

// StreamEvent is a wrapper for all event types sent to clients.
type StreamEvent struct {
	Type      EventType `json:"type"`
	Timestamp int64     `json:"timestamp"`
	Seq       uint64    `json:"seq,omitempty"`
	Data      any       `json:"data"`

	// encoded is the wire form, marshalled once when the event is fanned out
	// so every connected client writes the same bytes instead of encoding
	// the event again (cost and payload grow with the number of viewers).
	encoded []byte
}

// wireBytes returns the event's JSON encoding, reusing the one made at
// fan-out time. Per-client initial-state events are encoded on demand.
func (e *StreamEvent) wireBytes() ([]byte, error) {
	if e.encoded != nil {
		return e.encoded, nil
	}

	return json.Marshal(e)
}

const (
	// eventCacheSlots is how many recent slots of slot-scoped events are
	// kept for replay to newly connecting clients (current slot included).
	eventCacheSlots = 5

	// maxCachedEvents bounds the replay cache regardless of slot pruning.
	maxCachedEvents = 2000

	// maxStreamClients and maxStreamClientsPerIP bound the open event
	// streams of a publicly served UI: every stream holds a goroutine and a
	// replay-sized buffer, so an unbounded count is a cheap way to exhaust
	// the process. A browser tab holds one stream.
	maxStreamClients      = 1000
	maxStreamClientsPerIP = 16

	// headVoteFlushInterval coalesces head-vote updates for the stream: the
	// tracker reports a participation step up to every 100 ms per slot, the
	// graph needs a few points per second. Threshold crossings bypass it.
	headVoteFlushInterval = 250 * time.Millisecond
)

// cachedStreamEvent tags a broadcast event with the slot it belongs to so
// the replay cache can be pruned per slot.
type cachedStreamEvent struct {
	slot  phase0.Slot
	event *StreamEvent
}

// SlotStartEvent is sent when a new slot starts.
type SlotStartEvent struct {
	Slot          uint64 `json:"slot"`
	SlotStartTime int64  `json:"slot_start_time"`
}

// BuildTargetStreamEvent reports a build target's lifecycle (SSE
// build_target): started, no_payload or superseded.
type BuildTargetStreamEvent struct {
	Slot      uint64 `json:"slot"`
	Candidate string `json:"candidate,omitempty"`
	Seq       uint64 `json:"seq"`
	Status    string `json:"status"`
	// Engine / Testing tell which builds run (started).
	Engine            bool   `json:"engine,omitempty"`
	Testing           bool   `json:"testing,omitempty"`
	TestingSkipReason string `json:"testing_skip_reason,omitempty"`
	TxSource          string `json:"tx_source,omitempty"`
	PayloadSource     string `json:"payload_source,omitempty"`
	// The parent tuple the target builds on (started).
	ParentBlockHash string `json:"parent_block_hash,omitempty"`
	ParentBlockRoot string `json:"parent_block_root,omitempty"`
	Error           string `json:"error,omitempty"`
	At              int64  `json:"at"`
}

// EngineBuildStreamEvent reports a target's engine build (SSE
// engine_build): started, then ready with the build's own payload, or
// failed.
type EngineBuildStreamEvent struct {
	Slot      uint64             `json:"slot"`
	Candidate string             `json:"candidate,omitempty"`
	Seq       uint64             `json:"seq"`
	Status    string             `json:"status"`
	StartedAt int64              `json:"started_at"`
	Calls     *EngineCallsStream `json:"calls,omitempty"`
	Payload   *StreamPayload     `json:"payload,omitempty"`
	Error     string             `json:"error,omitempty"`
	At        int64              `json:"at"`
}

// TestingBuildStreamEvent reports one testing run (SSE testing_build):
// building, then ready with the run's own payload, failed or skipped.
type TestingBuildStreamEvent struct {
	Slot       uint64                          `json:"slot"`
	Candidate  string                          `json:"candidate,omitempty"`
	Seq        uint64                          `json:"seq"`
	Run        int                             `json:"run"`
	Status     string                          `json:"status"`
	TxSource   string                          `json:"tx_source,omitempty"`
	Payload    *StreamPayload                  `json:"payload,omitempty"`
	Info       *payload_builder.LocalBuildInfo `json:"info,omitempty"`
	SkipReason string                          `json:"skip_reason,omitempty"`
	Error      string                          `json:"error,omitempty"`
	StartedAt  int64                           `json:"started_at"`
	At         int64                           `json:"at"`
}

// PayloadSelectedStreamEvent names the payload feeding a target's bids from
// now on (SSE payload_selected): the payload itself arrived with its build's
// event under the same block hash.
type PayloadSelectedStreamEvent struct {
	Slot      uint64                   `json:"slot"`
	Candidate string                   `json:"candidate,omitempty"`
	Seq       uint64                   `json:"seq"`
	Build     payload_builder.BuildRef `json:"build"`
	BlockHash string                   `json:"block_hash"`
	Reason    string                   `json:"reason"`
	Fallback  bool                     `json:"fallback,omitempty"`
	At        int64                    `json:"at"`
}

// PayloadAttributesStreamEvent is sent when a payload_attributes event is
// received from the beacon node. It arrives before the slot it targets
// (ProposalSlot), so the WebUI renders it on the parent slot's graph.
type PayloadAttributesStreamEvent struct {
	ProposalSlot          uint64 `json:"proposal_slot"`
	ProposerIndex         uint64 `json:"proposer_index"`
	ParentBlockHash       string `json:"parent_block_hash"`
	ParentBlockRoot       string `json:"parent_block_root"`
	ParentBlockNumber     uint64 `json:"parent_block_number"`
	Timestamp             uint64 `json:"timestamp"`
	PrevRandao            string `json:"prev_randao"`
	FeeRecipient          string `json:"fee_recipient"`
	ParentBeaconBlockRoot string `json:"parent_beacon_block_root"`
	TargetGasLimit        uint64 `json:"target_gas_limit"`
	WithdrawalsCount      int    `json:"withdrawals_count"`
	ReceivedAt            int64  `json:"received_at"`
	InclusionListCount    int    `json:"inclusion_list_count"`
}

// EngineCallsStream times the engine build's two calls (unix ms): the build
// line draws them solid and the wait in between dashed.
type EngineCallsStream struct {
	ForkchoiceStart int64 `json:"fcu_start"`
	ForkchoiceEnd   int64 `json:"fcu_end"`
	GetPayloadStart int64 `json:"get_payload_start"`
	GetPayloadEnd   int64 `json:"get_payload_end"`
}

// StreamPayload is one built payload as the UI keeps it under its block
// hash: the build that produced it and its properties (list fields
// aggregated to counts).
type StreamPayload struct {
	BlockHash string                   `json:"block_hash"`
	Build     payload_builder.BuildRef `json:"build"`
	Candidate string                   `json:"candidate,omitempty"`
	BuiltAt   int64                    `json:"built_at"`
	// InclusionList is the inclusion list view the payload was built
	// against (Heze; absent before).
	InclusionList *payload_builder.InclusionListBuild `json:"inclusion_list,omitempty"`
	// Parent tuple this payload was built on: the execution parent (hash and,
	// where known, its block number) and the beacon parent (root and its
	// slot), so the UI can show what the payload actually extends.
	ParentBlockHash   string `json:"parent_block_hash"`
	ParentBlockNumber uint64 `json:"parent_block_number,omitempty"`
	ParentBlockRoot   string `json:"parent_block_root,omitempty"`
	ParentSlot        uint64 `json:"parent_slot,omitempty"`
	BlockValue        string `json:"block_value"`

	BlockNumber     uint64 `json:"block_number,omitempty"`
	FeeRecipient    string `json:"fee_recipient,omitempty"`
	GasLimit        uint64 `json:"gas_limit,omitempty"`
	GasUsed         uint64 `json:"gas_used,omitempty"`
	BaseFeePerGas   string `json:"base_fee_per_gas,omitempty"` // wei
	ExtraData       string `json:"extra_data,omitempty"`       // 0x-hex
	BlobGasUsed     uint64 `json:"blob_gas_used,omitempty"`
	ExcessBlobGas   uint64 `json:"excess_blob_gas,omitempty"`
	NumTransactions int    `json:"num_transactions"`
	NumWithdrawals  int    `json:"num_withdrawals"`
	NumBlobs        int    `json:"num_blobs"`
	NumExecRequests int    `json:"num_exec_requests"`
}

// BidSubmittedEvent is sent when we submit a bid (success or failure).
type BidSubmittedEvent struct {
	Slot      uint64 `json:"slot"`
	BlockHash string `json:"block_hash"`
	Value     uint64 `json:"value"`
	BidCount  int    `json:"bid_count"`
	Timestamp int64  `json:"timestamp"`
	Success   bool   `json:"success"`
	Error     string `json:"error,omitempty"`
	Warning   string `json:"warning,omitempty"`

	// Full bid message properties (blob commitments aggregated to a count).
	ExecutionPayment uint64 `json:"execution_payment,omitempty"`
	FeeRecipient     string `json:"fee_recipient,omitempty"`
	GasLimit         uint64 `json:"gas_limit,omitempty"`
	BuilderIndex     uint64 `json:"builder_index,omitempty"`
	// KeyIndex is the managed builder key that signed the bid. With several
	// keys bidding one slot, the builder index alone does not say which of ours
	// it was.
	KeyIndex           *uint64 `json:"key_index,omitempty"`
	ParentBlockHash    string  `json:"parent_block_hash,omitempty"`
	ParentBlockRoot    string  `json:"parent_block_root,omitempty"`
	NumBlobCommitments int     `json:"num_blob_commitments,omitempty"`
}

// HeadReceivedEvent is sent when a head event is received.
type HeadReceivedEvent struct {
	Slot       uint64 `json:"slot"`
	BlockRoot  string `json:"block_root"`
	ReceivedAt int64  `json:"received_at"`
}

// RevealStartedStreamEvent is sent when a reveal attempt begins (envelope
// construction + submit call) so the UI can render the in-flight call live;
// the matching reveal event follows on completion.
type RevealStartedStreamEvent struct {
	Slot      uint64 `json:"slot"`
	Attempt   int    `json:"attempt"`
	StartedAt int64  `json:"started_at"`
	Timestamp int64  `json:"timestamp"`
}

// RevealStreamEvent is sent when we submit or skip a reveal (one per attempt).
// StartedAt/Timestamp bracket the attempt (construction + submit call) so the
// UI can render the call's duration; StartedAt is 0 on skips.
type RevealStreamEvent struct {
	Slot        uint64 `json:"slot"`
	Transport   string `json:"transport,omitempty"`
	Success     bool   `json:"success"`
	Skipped     bool   `json:"skipped"`
	SkipReason  string `json:"skip_reason,omitempty"` // plan_disabled | disabled | late | vote_gate_timeout (skips only)
	Error       string `json:"error,omitempty"`
	Attempt     int    `json:"attempt,omitempty"`
	MaxAttempts int    `json:"max_attempts,omitempty"`
	StartedAt   int64  `json:"started_at,omitempty"`
	Timestamp   int64  `json:"timestamp"`

	// Target names a reveal target publication (its redacted beacon URL, or
	// "primary"); empty on the slot's reveal itself.
	Target string `json:"target,omitempty"`

	// Envelope is the summary of the built (possibly unpublished) envelope;
	// absent on skips and pre-construction failures.
	Envelope *EnvelopeDetail `json:"envelope,omitempty"`
}

// BidStreamEvent represents a bid from any payload_builder.
type BidStreamEvent struct {
	Slot         uint64 `json:"slot"`
	BuilderIndex uint64 `json:"builder_index"`
	Value        uint64 `json:"value"`
	BlockHash    string `json:"block_hash"`
	IsOurs       bool   `json:"is_ours"`
	ReceivedAt   int64  `json:"received_at"`

	// Full bid message properties (blob commitments aggregated to a count).
	ExecutionPayment   uint64 `json:"execution_payment,omitempty"`
	FeeRecipient       string `json:"fee_recipient,omitempty"`
	GasLimit           uint64 `json:"gas_limit,omitempty"`
	ParentBlockHash    string `json:"parent_block_hash,omitempty"`
	ParentBlockRoot    string `json:"parent_block_root,omitempty"`
	NumBlobCommitments int    `json:"num_blob_commitments,omitempty"`
}

// SlotStateEvent represents the current state of a slot.
type SlotStateEvent struct {
	Slot            uint64 `json:"slot"`
	PayloadSelected bool   `json:"payload_selected"`
	BidCount        int    `json:"bid_count"`
	BidsClosed      bool   `json:"bids_closed"`
	BidIncluded     bool   `json:"bid_included"`
	Revealed        bool   `json:"revealed"`
	HighestBidOurs  bool   `json:"highest_bid_ours"`
	HighestBid      uint64 `json:"highest_bid"`
	OurBid          uint64 `json:"our_bid"`
}

// PayloadAvailableStreamEvent is sent when a payload becomes available.
type PayloadAvailableStreamEvent struct {
	Slot       uint64 `json:"slot"`
	BlockRoot  string `json:"block_root"`
	ReceivedAt int64  `json:"received_at"`

	EnvelopeDetail
}

// EnvelopeDetail is the display summary of an execution payload envelope
// (list fields aggregated to counts). Embedded in the payload_available and
// reveal stream events.
type EnvelopeDetail struct {
	BlockHash       string `json:"block_hash,omitempty"`
	BuilderIndex    uint64 `json:"builder_index,omitempty"`
	BlockNumber     uint64 `json:"block_number,omitempty"`
	GasLimit        uint64 `json:"gas_limit,omitempty"`
	GasUsed         uint64 `json:"gas_used,omitempty"`
	BaseFeePerGas   string `json:"base_fee_per_gas,omitempty"` // wei
	ExtraData       string `json:"extra_data,omitempty"`       // 0x-hex
	BlobGasUsed     uint64 `json:"blob_gas_used,omitempty"`
	NumTransactions int    `json:"num_transactions,omitempty"`
	NumWithdrawals  int    `json:"num_withdrawals,omitempty"`
	NumExecRequests int    `json:"num_exec_requests,omitempty"`
}

// fillEnvelopeDetail reduces a signed execution payload envelope to the
// display summary.
func fillEnvelopeDetail(detail *EnvelopeDetail, envelope *eth2all.SignedExecutionPayloadEnvelope) {
	if envelope == nil || envelope.Message == nil {
		return
	}

	msg := envelope.Message
	detail.BuilderIndex = uint64(msg.BuilderIndex)

	if ep := msg.Payload; ep != nil {
		detail.BlockHash = fmt.Sprintf("%#x", ep.BlockHash)
		detail.BlockNumber = ep.BlockNumber
		detail.GasLimit = ep.GasLimit
		detail.GasUsed = ep.GasUsed
		detail.ExtraData = fmt.Sprintf("%#x", ep.ExtraData)
		detail.BlobGasUsed = ep.BlobGasUsed
		detail.NumTransactions = len(ep.Transactions)
		detail.NumWithdrawals = len(ep.Withdrawals)

		if ep.BaseFeePerGas != nil {
			detail.BaseFeePerGas = ep.BaseFeePerGas.Dec()
		}
	}

	if reqs := msg.ExecutionRequests; reqs != nil {
		detail.NumExecRequests = len(reqs.Deposits) + len(reqs.Withdrawals) +
			len(reqs.Consolidations) + len(reqs.BuilderDeposits) + len(reqs.BuilderExits) +
			len(reqs.ValidatorPQRegistrations) + len(reqs.BuilderPQRegistrations)
	}
}

// BuilderInfoEvent contains builder identity and balance information. The
// identity fields describe the primary key; the fleet totals summarise every
// managed key (they equal the primary's values on a single-key deployment).
type BuilderInfoEvent struct {
	BuilderPubkey     string `json:"builder_pubkey"`
	BuilderIndex      uint64 `json:"builder_index"`
	IsRegistered      bool   `json:"is_registered"`
	CLBalance         uint64 `json:"cl_balance_gwei"`
	PendingPayments   uint64 `json:"pending_payments_gwei"`
	EffectiveBalance  uint64 `json:"effective_balance_gwei"`
	LifecycleEnabled  bool   `json:"lifecycle_enabled"`
	WalletAddress     string `json:"wallet_address,omitempty"`
	WalletBalance     string `json:"wallet_balance_wei,omitempty"`
	DepositEpoch      uint64 `json:"deposit_epoch"`
	WithdrawableEpoch uint64 `json:"withdrawable_epoch"`

	// Fleet summary of the managed builder key set.
	KeyCount             uint64 `json:"key_count"`
	KeyTarget            uint64 `json:"key_target"`
	KeysActive           uint64 `json:"keys_active"`
	TotalBalance         uint64 `json:"total_balance_gwei"`
	TotalPendingPayments uint64 `json:"total_pending_payments_gwei"`
	TotalEffective       uint64 `json:"total_effective_gwei"`
}

// BuilderKeysStreamEvent is the full managed key set, pushed on every change so
// the keys view stays live without polling.
type BuilderKeysStreamEvent struct {
	Keys      []*builder_keys.State  `json:"keys"`
	Aggregate builder_keys.Aggregate `json:"aggregate"`
}

// HeadVotesStreamEvent is sent when head vote participation changes.
type HeadVotesStreamEvent struct {
	Slot             uint64  `json:"slot"`
	BlockRoot        string  `json:"block_root"`
	ParticipationPct float64 `json:"participation_pct"`
	ParticipationETH uint64  `json:"participation_eth"`
	TotalSlotETH     uint64  `json:"total_slot_eth"`
	VoteCount        int     `json:"vote_count"`
	Estimated        bool    `json:"estimated"`
	SampledPct       float64 `json:"sampled_pct"`
	ThresholdPct     float64 `json:"threshold_pct"`
	ThresholdMet     bool    `json:"threshold_met"`
	Timestamp        int64   `json:"timestamp"`
}

// SlotResultUpdatedEvent tells viewers that a slot's result record changed;
// the record itself is served by GET /api/v1/slot-results.
type SlotResultUpdatedEvent struct {
	Slot uint64 `json:"slot"`
}

// BlockDetailStreamEvent is the display summary of an imported beacon block
// (extracted from the head vote tracker's coverage block fetch; list fields
// aggregated to counts).
type BlockDetailStreamEvent struct {
	Slot          uint64 `json:"slot"`
	ProposerIndex uint64 `json:"proposer_index"`
	ParentRoot    string `json:"parent_root"`
	StateRoot     string `json:"state_root"`
	Graffiti      string `json:"graffiti"` // 0x-hex

	NumAttestations        int `json:"num_attestations"`
	NumProposerSlashings   int `json:"num_proposer_slashings,omitempty"`
	NumAttesterSlashings   int `json:"num_attester_slashings,omitempty"`
	NumDeposits            int `json:"num_deposits,omitempty"`
	NumVoluntaryExits      int `json:"num_voluntary_exits,omitempty"`
	NumBLSChanges          int `json:"num_bls_changes,omitempty"`
	SyncParticipation      int `json:"sync_participation"`
	NumBlobCommitments     int `json:"num_blob_commitments,omitempty"`
	NumPayloadAttestations int `json:"num_payload_attestations,omitempty"`

	// Gloas+: the winning builder bid embedded in the block.
	Bid *BlockDetailBid `json:"bid,omitempty"`
	// Pre-Gloas: in-block execution payload summary.
	Payload *BlockDetailPayload `json:"payload,omitempty"`

	Timestamp int64 `json:"timestamp"`
}

type BlockDetailBid struct {
	BuilderIndex     uint64 `json:"builder_index"`
	ValueGwei        uint64 `json:"value_gwei"`
	ExecutionPayment uint64 `json:"execution_payment_gwei"`
	BlockHash        string `json:"block_hash"`
	ParentBlockHash  string `json:"parent_block_hash"`
	GasLimit         uint64 `json:"gas_limit"`
	FeeRecipient     string `json:"fee_recipient"`
	NumBlobKZGs      int    `json:"num_blob_kzgs,omitempty"`
}

type BlockDetailPayload struct {
	BlockNumber     uint64 `json:"block_number"`
	BlockHash       string `json:"block_hash"`
	GasLimit        uint64 `json:"gas_limit"`
	GasUsed         uint64 `json:"gas_used"`
	NumTransactions int    `json:"num_transactions"`
	NumWithdrawals  int    `json:"num_withdrawals"`
}

// VoteCoverageStreamEvent reports how many next-block attesters were seen as
// raw single attestations beforehand, overall and within the sampled
// committees. `estimated` marks participation as extrapolated from sampled
// subnets; `low` marks the vote graph unreliable.
type VoteCoverageStreamEvent struct {
	Slots            int     `json:"slots"`
	Attesters        int     `json:"attesters"`
	SeenPct          float64 `json:"seen_pct"`
	SampledAttesters int     `json:"sampled_attesters"`
	SampledPct       float64 `json:"sampled_pct"`
	SampledSeenPct   float64 `json:"sampled_seen_pct"`
	Estimated        bool    `json:"estimated"`
	Low              bool    `json:"low"`
}

// BidWonStreamEvent is sent when a bid is won (block successfully delivered).
type BidWonStreamEvent struct {
	Slot            uint64 `json:"slot"`
	BlockHash       string `json:"block_hash"`
	NumTransactions int    `json:"num_transactions"`
	NumPrivateTxs   *int   `json:"num_private_txs,omitempty"`
	NumBlobs        int    `json:"num_blobs"`
	ValueETH        string `json:"value_eth"`
	ValueWei        string `json:"value_wei"`
	Timestamp       int64  `json:"timestamp"`
}

// ServiceStatusEvent indicates which services are available and enabled.
type ServiceStatusEvent struct {
	EPBSAvailable         bool   `json:"epbs_available"`
	EPBSEnabled           bool   `json:"epbs_enabled"`
	EPBSRegistrationState string `json:"epbs_registration_state"`
	BuilderAPIAvailable   bool   `json:"builder_api_available"`
	BuilderAPIEnabled     bool   `json:"builder_api_enabled"`
	LifecycleAvailable    bool   `json:"lifecycle_available"`
	LifecycleEnabled      bool   `json:"lifecycle_enabled"`

	// Local build extension (testing_buildBlockV1): available follows the EL
	// probe, enabled the local_build.enabled setting.
	LocalBuildAvailable bool   `json:"local_build_available"`
	LocalBuildEnabled   bool   `json:"local_build_enabled"`
	LocalBuildReason    string `json:"local_build_reason,omitempty"`
	// Owned transaction pool: available when an EL RPC is configured, enabled
	// per the txpool.enabled setting.
	TxPoolAvailable bool `json:"txpool_available"`
	TxPoolEnabled   bool `json:"txpool_enabled"`
}

// LifecycleStreamEvent is sent when a lifecycle action occurs (deposit, topup, exit, state change).
type LifecycleStreamEvent struct {
	Action  string `json:"action"`  // "deposit", "topup", "exit", "state_change", "waiting_gloas", "balance_topup"
	Message string `json:"message"` // Human-readable description
	Status  string `json:"status"`  // "info", "success", "warning", "error"
}

// BuilderAPIGetHeaderReceivedEvent is sent when a getHeader request is received.
type BuilderAPIGetHeaderReceivedEvent struct {
	Slot       uint64 `json:"slot"`
	ParentHash string `json:"parent_hash"`
	Pubkey     string `json:"pubkey"`
	ReceivedAt int64  `json:"received_at"`
}

// BuilderAPIGetHeaderDeliveredEvent is sent when a header is successfully delivered.
type BuilderAPIGetHeaderDeliveredEvent struct {
	Slot        uint64 `json:"slot"`
	BlockHash   string `json:"block_hash"`
	BlockValue  string `json:"block_value"`
	DeliveredAt int64  `json:"delivered_at"`
}

// BuilderAPISubmitBlindedReceivedEvent is sent when a submitBlindedBlock request is received.
type BuilderAPISubmitBlindedReceivedEvent struct {
	Slot       uint64 `json:"slot"`
	BlockHash  string `json:"block_hash"`
	ReceivedAt int64  `json:"received_at"`
}

// BuilderAPISubmitBlindedDeliveredEvent is sent when a blinded block is successfully published.
type BuilderAPISubmitBlindedDeliveredEvent struct {
	Slot        uint64 `json:"slot"`
	BlockHash   string `json:"block_hash"`
	DeliveredAt int64  `json:"delivered_at"`
}

// BuilderAPIGetBidReceivedEvent is sent when a Gloas getExecutionPayloadBid request is received.
type BuilderAPIGetBidReceivedEvent struct {
	Slot       uint64 `json:"slot"`
	ParentHash string `json:"parent_hash"`
	Pubkey     string `json:"pubkey"`
	ReceivedAt int64  `json:"received_at"`
}

// BuilderAPIGetBidDeliveredEvent is sent when a Gloas execution payload bid is delivered.
type BuilderAPIGetBidDeliveredEvent struct {
	Slot        uint64 `json:"slot"`
	BlockHash   string `json:"block_hash"`
	BlockValue  string `json:"block_value"`
	DeliveredAt int64  `json:"delivered_at"`
}

// BuilderAPISubmitBlockReceivedEvent is sent when a Gloas submitSignedBeaconBlock request is received.
type BuilderAPISubmitBlockReceivedEvent struct {
	Slot       uint64 `json:"slot"`
	BlockHash  string `json:"block_hash"`
	ReceivedAt int64  `json:"received_at"`
}

// BuilderAPISubmitBlockDeliveredEvent is sent when a Gloas envelope is successfully published.
type BuilderAPISubmitBlockDeliveredEvent struct {
	Slot        uint64 `json:"slot"`
	BlockHash   string `json:"block_hash"`
	DeliveredAt int64  `json:"delivered_at"`
}

// EventStreamManager manages SSE connections and event broadcasting.
type EventStreamManager struct {
	builderSvc    *payload_builder.Service
	epbsSvc       *p2p_bidder.Service    // Optional ePBS service for bid events
	lifecycleMgr  *lifecycle.Manager     // Optional lifecycle manager for balance info
	keys          *builder_keys.Registry // Managed builder key set
	chainSvc      chain.Service          // Optional chain service for head vote tracking
	builderAPISvc *builderapi.Server     // Optional Builder API server

	revealSvc        *payload_bidder.RevealService    // Optional shared reveal service (Gloas+)
	inclusionTracker *payload_bidder.InclusionTracker // Optional shared inclusion tracker
	payments         *payload_bidder.PaymentTracker   // Optional shared payment tracker (Gloas+)
	planSvc          *action_plan.PlanService         // Optional action plan service
	resultTracker    *slot_results.Tracker            // Optional slot results tracker

	clients map[chan *StreamEvent]struct{}
	// streamsPerIP counts open event streams per client IP (guarded by mu).
	streamsPerIP map[string]int

	// sources are the read-only stores of the slot outlook and the config
	// event's setting sources (see AttachSources).
	sources outlookSources
	// mu guards clients, eventCache and seq. Broadcasts, cache appends and
	// client registration all serialize on it, so a new client's replay
	// prefill plus subsequent live events form one ordered, gapless,
	// duplicate-free sequence.
	mu         sync.Mutex
	eventCache []cachedStreamEvent
	seq        uint64
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup

	// Track slot states for UI
	slotStates   map[phase0.Slot]*SlotStateEvent
	slotStatesMu sync.RWMutex

	// Head roots already broadcast per slot (guarded by slotStatesMu). The BN
	// may emit repeated head events for the same block; only the first per
	// (slot, root) is forwarded so followups don't re-stamp the received time.
	seenHeadRoots map[phase0.Slot]map[phase0.Root]struct{}

	// Track last sent stats to avoid spam
	lastStats   StatsResponse
	lastStatsMu sync.Mutex

	// Track last sent builder info to avoid spam
	lastBuilderInfo   BuilderInfoEvent
	lastBuilderInfoMu sync.Mutex

	// Track last sent service status to avoid spam
	lastServiceStatus   ServiceStatusEvent
	lastServiceStatusMu sync.Mutex

	// Track the last broadcast pool version to avoid spam
	lastTxPoolVersion   uint64
	lastTxPoolVersionMu sync.Mutex

	// The local build status is re-sent when its encoding changed (a probe,
	// a setting, a plan check verdict).
	planVerifier atomic.Pointer[tx_plan_verifier.Verifier]
	// lastNextBlock is the latest next block estimates (public form), sent
	// to new connections.
	lastNextBlock          atomic.Pointer[NextBlockEstimates]
	lastLocalBuildStatus   []byte
	lastLocalBuildStatusMu sync.Mutex
}

// NewEventStreamManager creates a new event stream manager.
func NewEventStreamManager(
	builderSvc *payload_builder.Service,
	epbsSvc *p2p_bidder.Service,
	lifecycleMgr *lifecycle.Manager,
	keys *builder_keys.Registry,
	chainSvc chain.Service,
	builderAPISvc *builderapi.Server,
	revealSvc *payload_bidder.RevealService,
	inclusionTracker *payload_bidder.InclusionTracker,
	payments *payload_bidder.PaymentTracker,
	planSvc *action_plan.PlanService,
	resultTracker *slot_results.Tracker,
) *EventStreamManager {
	ctx, cancel := context.WithCancel(context.Background())

	return &EventStreamManager{
		builderSvc:       builderSvc,
		epbsSvc:          epbsSvc,
		lifecycleMgr:     lifecycleMgr,
		keys:             keys,
		chainSvc:         chainSvc,
		builderAPISvc:    builderAPISvc,
		revealSvc:        revealSvc,
		inclusionTracker: inclusionTracker,
		payments:         payments,
		planSvc:          planSvc,
		resultTracker:    resultTracker,
		clients:          make(map[chan *StreamEvent]struct{}, 8),
		streamsPerIP:     make(map[string]int, 8),
		eventCache:       make([]cachedStreamEvent, 0, 256),
		// Seed the sequence from wall-clock micros so it stays monotonic
		// across restarts: clients keep their highest processed seq to
		// dedupe replays and would otherwise drop every event after a
		// restart.
		seq:           uint64(time.Now().UnixMicro()),
		ctx:           ctx,
		cancel:        cancel,
		slotStates:    make(map[phase0.Slot]*SlotStateEvent, 16),
		seenHeadRoots: make(map[phase0.Slot]map[phase0.Root]struct{}, 16),
	}
}

// Start begins the event stream manager.
func (m *EventStreamManager) Start() {
	// Subscribe to the build targets' events (targets, engine builds,
	// testing runs, selections), in the order they happened.
	buildSub := m.builderSvc.SubscribeBuildEvents(256, false)

	// Subscribe to beacon events
	headSub := m.builderSvc.GetCLClient().Events().SubscribeHead()
	bidSub := m.builderSvc.GetCLClient().Events().SubscribeBids()
	payloadAvailSub := m.builderSvc.GetCLClient().Events().SubscribePayloadAvailable()
	payloadAttrSub := m.builderSvc.GetCLClient().Events().SubscribePayloadAttributes()

	// Subscribe to bid submission events from ePBS service (if available).
	// The subscriptions below must stay alive for the event loop's lifetime,
	// so they are unsubscribed in the goroutine's teardown, not here.
	var bidSubmitSub *utils.Subscription[*p2p_bidder.BidSubmissionEvent]

	var bidSubmitChan <-chan *p2p_bidder.BidSubmissionEvent

	if m.epbsSvc != nil {
		bidSubmitSub = m.epbsSvc.SubscribeBidSubmissions(16, false)
		bidSubmitChan = bidSubmitSub.Channel()
	}

	// Subscribe to reveal results from the shared reveal service (if available)
	var revealSub *utils.Subscription[*payload_bidder.RevealResult]

	var revealChan <-chan *payload_bidder.RevealResult

	var revealStartSub *utils.Subscription[*payload_bidder.RevealStarted]

	var revealStartChan <-chan *payload_bidder.RevealStarted

	if m.revealSvc != nil {
		revealSub = m.revealSvc.SubscribeResults(16, false)
		revealChan = revealSub.Channel()
		revealStartSub = m.revealSvc.SubscribeStarts(16, false)
		revealStartChan = revealStartSub.Channel()
	}

	// Subscribe to payload inclusion events from the shared inclusion tracker (if available)
	var bidIncludedSub *utils.Subscription[*payload_bidder.PayloadIncludedEvent]

	var bidIncludedChan <-chan *payload_bidder.PayloadIncludedEvent

	if m.inclusionTracker != nil {
		bidIncludedSub = m.inclusionTracker.SubscribeIncluded(16, false)
		bidIncludedChan = bidIncludedSub.Channel()
	}

	// Wire lifecycle event callback (if lifecycle manager available)
	if m.lifecycleMgr != nil {
		m.lifecycleMgr.SetEventCallback(func(event *lifecycle.LifecycleEvent) {
			m.BroadcastLifecycle(event.Action, event.Message, event.Status)
		})
	}

	// Subscribe to action plan changes (if plan service available)
	var planChangeSub *utils.Subscription[*action_plan.PlanChangeEvent]

	var planChangeChan <-chan *action_plan.PlanChangeEvent

	var ruleChangeSub *utils.Subscription[*action_plan.RuleChangeEvent]

	var ruleChangeChan <-chan *action_plan.RuleChangeEvent

	if m.planSvc != nil {
		planChangeSub = m.planSvc.SubscribeChanges(16)
		planChangeChan = planChangeSub.Channel()
		ruleChangeSub = m.planSvc.SubscribeRuleChanges(16)
		ruleChangeChan = ruleChangeSub.Channel()
	}

	// Subscribe to slot result updates (if results tracker available). SSE is
	// an invalidation/fast-update channel; the REST range endpoints are the
	// source of truth, so lossy non-blocking delivery is fine.
	var resultUpdateSub *utils.Subscription[*slot_results.SlotResult]

	var resultUpdateChan <-chan *slot_results.SlotResult

	if m.resultTracker != nil {
		resultUpdateSub = m.resultTracker.SubscribeUpdates(64)
		resultUpdateChan = resultUpdateSub.Channel()
	}

	// Subscribe to builder key set changes (if lifecycle management available).
	// Lossy delivery is fine: every event carries the complete key set, so a
	// dropped one is superseded by the next.
	var keyChangeSub *utils.Subscription[*builder_keys.ChangeEvent]

	var keyChangeChan <-chan *builder_keys.ChangeEvent

	if registry := m.keyRegistry(); registry != nil {
		keyChangeSub = registry.SubscribeChanges(8, false)
		keyChangeChan = keyChangeSub.Channel()
	}

	// Subscribe to head vote + subnet coverage updates (if chain service available)
	var hvSub *utils.Subscription[*chain.HeadVoteUpdate]

	var headVoteChan <-chan *chain.HeadVoteUpdate

	var covSub *utils.Subscription[*chain.SubnetCoverage]

	var coverageChan <-chan *chain.SubnetCoverage

	var blockDetailSub *utils.Subscription[*eth2all.SignedBeaconBlock]

	var blockDetailChan <-chan *eth2all.SignedBeaconBlock

	if m.chainSvc != nil {
		if tracker := m.chainSvc.GetHeadVoteTracker(); tracker != nil {
			covSub = tracker.SubscribeCoverage()
			coverageChan = covSub.Channel()
			blockDetailSub = tracker.SubscribeBlocks()
			blockDetailChan = blockDetailSub.Channel()
			hvSub = tracker.SubscribeUpdates()
			headVoteChan = hvSub.Channel()
		}
	}

	m.wg.Add(1)

	go func() {
		defer m.wg.Done()
		defer buildSub.Unsubscribe()
		defer headSub.Unsubscribe()
		defer bidSub.Unsubscribe()
		defer payloadAvailSub.Unsubscribe()
		defer payloadAttrSub.Unsubscribe()

		if bidSubmitSub != nil {
			defer bidSubmitSub.Unsubscribe()
		}

		if revealSub != nil {
			defer revealSub.Unsubscribe()
		}

		if revealStartSub != nil {
			defer revealStartSub.Unsubscribe()
		}

		if bidIncludedSub != nil {
			defer bidIncludedSub.Unsubscribe()
		}

		if hvSub != nil {
			defer hvSub.Unsubscribe()
		}

		if covSub != nil {
			defer covSub.Unsubscribe()
		}

		if blockDetailSub != nil {
			defer blockDetailSub.Unsubscribe()
		}

		if planChangeSub != nil {
			defer planChangeSub.Unsubscribe()
		}

		if ruleChangeSub != nil {
			defer ruleChangeSub.Unsubscribe()
		}

		if resultUpdateSub != nil {
			defer resultUpdateSub.Unsubscribe()
		}

		if keyChangeSub != nil {
			defer keyChangeSub.Unsubscribe()
		}

		// Slot tracking ticker
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()

		votes := newHeadVoteCoalescer()

		voteFlush := time.NewTicker(headVoteFlushInterval)
		defer voteFlush.Stop()

		var lastSlot phase0.Slot

		for {
			select {
			case <-m.ctx.Done():
				return

			case event := <-buildSub.Channel():
				m.handleBuildEvent(event)

			case event := <-headSub.Channel():
				m.handleHeadEvent(event)

			case event := <-bidSub.Channel():
				m.handleBidEvent(event)

			case event := <-payloadAvailSub.Channel():
				m.handlePayloadAvailableEvent(event)

			case event := <-payloadAttrSub.Channel():
				m.handlePayloadAttributesEvent(event)

			case event, ok := <-bidSubmitChan:
				if !ok {
					// Channel closed: disable this select case (nil channels block forever).
					bidSubmitChan = nil
					continue
				}

				m.handleBidSubmissionEvent(event)

			case event, ok := <-headVoteChan:
				if !ok {
					headVoteChan = nil
					continue
				}

				if votes.add(event) {
					m.handleHeadVoteUpdate(event)
				}

			case <-voteFlush.C:
				for _, event := range votes.drain() {
					m.handleHeadVoteUpdate(event)
				}

			case event, ok := <-coverageChan:
				if !ok {
					coverageChan = nil
					continue
				}

				m.Broadcast(&StreamEvent{
					Type:      EventTypeVoteCoverage,
					Timestamp: time.Now().UnixMilli(),
					Data:      voteCoverageEvent(event),
				})

			case event, ok := <-blockDetailChan:
				if !ok {
					blockDetailChan = nil
					continue
				}

				m.handleBlockDetail(event)

			case event, ok := <-planChangeChan:
				if !ok {
					planChangeChan = nil
					continue
				}

				// The stream reaches every viewer: explicit transaction lists
				// stay out of it (logged-in views refetch over REST).
				m.Broadcast(&StreamEvent{
					Type:      EventTypeActionPlanUpdated,
					Timestamp: time.Now().UnixMilli(),
					Data: action_plan.PlanChangeEvent{
						Slots: event.Slots,
						Plans: action_plan.RedactedPlans(event.Plans),
					},
				})
				m.broadcastSlotOutlook(m.builderSvc.GetCurrentSlot())

			case event, ok := <-ruleChangeChan:
				if !ok {
					ruleChangeChan = nil
					continue
				}

				m.Broadcast(&StreamEvent{
					Type:      EventTypeActionPlanRulesUpdated,
					Timestamp: time.Now().UnixMilli(),
					Data:      action_plan.RuleChangeEvent{Rules: action_plan.RedactedRules(event.Rules)},
				})
				m.broadcastSlotOutlook(m.builderSvc.GetCurrentSlot())

			case event, ok := <-resultUpdateChan:
				if !ok {
					resultUpdateChan = nil
					continue
				}

				// An invalidation only: the record is several KB and only
				// the views showing that slot need it, so they refetch it.
				m.Broadcast(&StreamEvent{
					Type:      EventTypeSlotResultUpdated,
					Timestamp: time.Now().UnixMilli(),
					Data:      SlotResultUpdatedEvent{Slot: uint64(event.Slot)},
				})

			case event, ok := <-keyChangeChan:
				if !ok {
					keyChangeChan = nil
					continue
				}

				m.Broadcast(&StreamEvent{
					Type:      EventTypeBuilderKeys,
					Timestamp: time.Now().UnixMilli(),
					Data: BuilderKeysStreamEvent{
						Keys:      event.States,
						Aggregate: event.Aggregate,
					},
				})

			case event, ok := <-revealChan:
				if !ok {
					revealChan = nil
					continue
				}

				m.BroadcastReveal(event)

			case event, ok := <-revealStartChan:
				if !ok {
					revealStartChan = nil
					continue
				}

				m.broadcastForSlot(event.Slot, &StreamEvent{
					Type:      EventTypeRevealStarted,
					Timestamp: time.Now().UnixMilli(),
					Data: RevealStartedStreamEvent{
						Slot:      uint64(event.Slot),
						Attempt:   event.Attempt,
						StartedAt: event.StartedAt.UnixMilli(),
						Timestamp: event.StartedAt.UnixMilli(),
					},
				})

			case event, ok := <-bidIncludedChan:
				if !ok {
					bidIncludedChan = nil
					continue
				}

				m.broadcastForSlot(event.Payload.Attributes.ProposalSlot, &StreamEvent{
					Type:      EventTypeBidIncluded,
					Timestamp: time.Now().UnixMilli(),
					Data: map[string]any{
						"slot":       uint64(event.Payload.Attributes.ProposalSlot),
						"block_hash": fmt.Sprintf("0x%x", event.BlockInfo.ExecutionBlockHash[:]),
						"bid_value":  event.BidValueGwei,
					},
				})

				// The inclusion tracker's won-block record doubles as the
				// bid_won event (Builder API and p2p wins alike).
				if event.WonBlock != nil {
					m.BroadcastBidWon(event.WonBlock)
				}

			case <-ticker.C:
				currentSlot := m.builderSvc.GetCurrentSlot()
				if currentSlot != lastSlot {
					lastSlot = currentSlot
					m.handleSlotStart(currentSlot)
					m.broadcastSlotOutlook(currentSlot)
				}
				// Periodically send stats, builder info, service status and
				// pool stats (the latter only when the pool changed)
				m.sendStats()
				m.sendBuilderInfo()
				m.sendServiceStatus()
				m.sendTxPoolStats(false)
				m.sendLocalBuildStatus(false)
			}
		}
	}()
}

// Stop stops the event stream manager.
func (m *EventStreamManager) Stop() {
	m.cancel()
	m.wg.Wait()
}

// RegisterClient registers a new SSE client and returns its event channel.
// The channel is prefilled with the replay cache (the slot-scoped events of
// the last eventCacheSlots slots) so the client can restore the slot graph
// and event log. Because registration and broadcasting serialize on m.mu,
// the replay and subsequent live events form one ordered, gapless stream.
func (m *EventStreamManager) RegisterClient() chan *StreamEvent {
	m.mu.Lock()
	defer m.mu.Unlock()

	ch := make(chan *StreamEvent, len(m.eventCache)+64)
	for _, cached := range m.eventCache {
		ch <- cached.event
	}

	m.clients[ch] = struct{}{}

	return ch
}

// AcquireStream reserves a stream slot for a client IP, refusing when the
// global or the per-IP limit is reached. Every successful call must be
// paired with ReleaseStream.
func (m *EventStreamManager) AcquireStream(ip string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	total := 0
	for _, n := range m.streamsPerIP {
		total += n
	}

	if total >= maxStreamClients || m.streamsPerIP[ip] >= maxStreamClientsPerIP {
		return false
	}

	m.streamsPerIP[ip]++

	return true
}

// ReleaseStream frees a slot reserved by AcquireStream.
func (m *EventStreamManager) ReleaseStream(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.streamsPerIP[ip] <= 1 {
		delete(m.streamsPerIP, ip)
		return
	}

	m.streamsPerIP[ip]--
}

// RemoveClient removes an SSE client.
func (m *EventStreamManager) RemoveClient(ch chan *StreamEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.clients, ch)
	close(ch)
}

// ClientCount is the number of connected stream clients.
func (m *EventStreamManager) ClientCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return len(m.clients)
}

// BroadcastNextBlock sends a new next block estimate (its public form) and
// keeps it for the initial state of new connections.
func (m *EventStreamManager) BroadcastNextBlock(estimate *NextBlockEstimates) {
	m.lastNextBlock.Store(estimate)

	m.Broadcast(&StreamEvent{
		Type:      EventTypeNextBlock,
		Timestamp: time.Now().UnixMilli(),
		Data:      estimate,
	})
}

// Broadcast sends an event to all connected clients. Events sent through
// this method are NOT recorded in the replay cache; slot-scoped events go
// through broadcastForSlot instead.
func (m *EventStreamManager) Broadcast(event *StreamEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.deliverLocked(event)
}

// broadcastForSlot broadcasts a slot-scoped event and records it in the
// replay cache so newly connecting clients receive the last eventCacheSlots
// slots of history.
func (m *EventStreamManager) broadcastForSlot(slot phase0.Slot, event *StreamEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.deliverLocked(event)

	m.eventCache = append(m.eventCache, cachedStreamEvent{slot: slot, event: event})
	if len(m.eventCache) > maxCachedEvents {
		overflow := len(m.eventCache) - maxCachedEvents
		m.eventCache = append(m.eventCache[:0:0], m.eventCache[overflow:]...)
	}
}

// deliverLocked stamps the event's sequence number and fans it out to all
// connected clients. Callers must hold m.mu.
func (m *EventStreamManager) deliverLocked(event *StreamEvent) {
	m.seq++
	event.Seq = m.seq

	encoded, err := json.Marshal(event)
	if err != nil {
		return
	}

	event.encoded = encoded

	for ch := range m.clients {
		select {
		case ch <- event:
		default:
			// Client is slow, skip
		}
	}
}

// pruneEventCache drops replay-cache entries older than the retention
// window (the eventCacheSlots most recent slots, current slot included).
func (m *EventStreamManager) pruneEventCache(currentSlot phase0.Slot) {
	if currentSlot < eventCacheSlots {
		return
	}

	minSlot := currentSlot - eventCacheSlots + 1

	m.mu.Lock()
	defer m.mu.Unlock()

	kept := make([]cachedStreamEvent, 0, len(m.eventCache))

	for _, cached := range m.eventCache {
		if cached.slot >= minSlot {
			kept = append(kept, cached)
		}
	}

	m.eventCache = kept
}

func (m *EventStreamManager) handleSlotStart(slot phase0.Slot) {
	genesis := m.builderSvc.GetGenesis()
	if genesis == nil {
		return
	}

	chainSpec := m.builderSvc.GetChainSpec()
	slotStartTime := genesis.GenesisTime.Add(chainSpec.SlotStartOffset(slot))

	m.broadcastForSlot(slot, &StreamEvent{
		Type:      EventTypeSlotStart,
		Timestamp: time.Now().UnixMilli(),
		Data: SlotStartEvent{
			Slot:          uint64(slot),
			SlotStartTime: slotStartTime.UnixMilli(),
		},
	})

	// Initialize slot state
	m.slotStatesMu.Lock()
	if _, ok := m.slotStates[slot]; !ok {
		m.slotStates[slot] = &SlotStateEvent{
			Slot: uint64(slot),
		}
	}
	m.slotStatesMu.Unlock()

	// Cleanup old states and replay-cache entries
	m.cleanupOldSlots(slot)
	m.pruneEventCache(slot)
}

func (m *EventStreamManager) handlePayloadAttributesEvent(event *beacon.PayloadAttributesEvent) {
	m.broadcastForSlot(event.ProposalSlot, &StreamEvent{
		Type:      EventTypePayloadAttributes,
		Timestamp: time.Now().UnixMilli(),
		Data: PayloadAttributesStreamEvent{
			ProposalSlot:          uint64(event.ProposalSlot),
			ProposerIndex:         uint64(event.ProposerIndex),
			ParentBlockHash:       fmt.Sprintf("0x%x", event.ParentBlockHash[:]),
			ParentBlockRoot:       fmt.Sprintf("0x%x", event.ParentBlockRoot[:]),
			ParentBlockNumber:     event.ParentBlockNumber,
			Timestamp:             event.Timestamp,
			PrevRandao:            fmt.Sprintf("0x%x", event.PrevRandao[:]),
			FeeRecipient:          event.SuggestedFeeRecipient.Hex(),
			ParentBeaconBlockRoot: fmt.Sprintf("0x%x", event.ParentBeaconBlockRoot[:]),
			TargetGasLimit:        event.TargetGasLimit,
			InclusionListCount:    len(event.InclusionListTransactions),
			WithdrawalsCount:      len(event.Withdrawals),
			ReceivedAt:            time.Now().UnixMilli(),
		},
	})
}

// handleBuildEvent forwards a build target event as its own slot-scoped
// event type.
func (m *EventStreamManager) handleBuildEvent(event payload_builder.BuildEvent) {
	switch e := event.(type) {
	case *payload_builder.BuildTargetEvent:
		data := BuildTargetStreamEvent{
			Slot:              uint64(e.Slot),
			Candidate:         string(e.Candidate),
			Seq:               e.Seq,
			Status:            e.Status,
			Engine:            e.Engine,
			Testing:           e.Testing,
			TestingSkipReason: e.TestingSkipReason,
			TxSource:          e.TxSource,
			PayloadSource:     e.PayloadSource,
			Error:             e.Error,
			At:                e.At.UnixMilli(),
		}

		if e.Attributes != nil {
			data.ParentBlockHash = fmt.Sprintf("%#x", e.Attributes.ParentBlockHash)
			data.ParentBlockRoot = fmt.Sprintf("%#x", e.Attributes.ParentBlockRoot)
		}

		m.broadcastForSlot(e.Slot, &StreamEvent{Type: EventTypeBuildTarget, Timestamp: time.Now().UnixMilli(), Data: data})

	case *payload_builder.EngineBuildEvent:
		data := EngineBuildStreamEvent{
			Slot:      uint64(e.Slot),
			Candidate: string(e.Candidate),
			Seq:       e.Seq,
			Status:    e.Status,
			StartedAt: e.StartedAt.UnixMilli(),
			Payload:   m.streamPayload(e.Payload),
			Error:     e.Error,
			At:        e.At.UnixMilli(),
		}

		if calls := e.Calls; calls != nil {
			data.Calls = &EngineCallsStream{
				ForkchoiceStart: calls.ForkchoiceStart.UnixMilli(),
				ForkchoiceEnd:   calls.ForkchoiceEnd.UnixMilli(),
				GetPayloadStart: calls.GetPayloadStart.UnixMilli(),
				GetPayloadEnd:   calls.GetPayloadEnd.UnixMilli(),
			}
		}

		m.broadcastForSlot(e.Slot, &StreamEvent{Type: EventTypeEngineBuild, Timestamp: time.Now().UnixMilli(), Data: data})

	case *payload_builder.TestingBuildEvent:
		m.broadcastForSlot(e.Slot, &StreamEvent{
			Type:      EventTypeTestingBuild,
			Timestamp: time.Now().UnixMilli(),
			Data: TestingBuildStreamEvent{
				Slot:       uint64(e.Slot),
				Candidate:  string(e.Candidate),
				Seq:        e.Seq,
				Run:        e.Run,
				Status:     e.Status,
				TxSource:   e.TxSource,
				Payload:    m.streamPayload(e.Payload),
				Info:       e.Info.Public(),
				SkipReason: e.SkipReason,
				Error:      e.Error,
				StartedAt:  e.StartedAt.UnixMilli(),
				At:         e.At.UnixMilli(),
			},
		})

	case *payload_builder.PayloadSelectedEvent:
		m.broadcastForSlot(e.Slot, &StreamEvent{
			Type:      EventTypePayloadSelected,
			Timestamp: time.Now().UnixMilli(),
			Data: PayloadSelectedStreamEvent{
				Slot:      uint64(e.Slot),
				Candidate: string(e.Candidate),
				Seq:       e.Seq,
				Build:     e.Build,
				BlockHash: fmt.Sprintf("%#x", e.BlockHash),
				Reason:    e.Reason,
				Fallback:  e.Fallback,
				At:        e.At.UnixMilli(),
			},
		})

		m.markPayloadSelected(e.Slot)
	}
}

// markPayloadSelected notes the slot's first selection on its slot state.
func (m *EventStreamManager) markPayloadSelected(slot phase0.Slot) {
	m.slotStatesMu.Lock()
	if state, ok := m.slotStates[slot]; ok {
		state.PayloadSelected = true
	} else {
		m.slotStates[slot] = &SlotStateEvent{
			Slot:            uint64(slot),
			PayloadSelected: true,
		}
	}
	m.slotStatesMu.Unlock()

	m.broadcastSlotState(slot)
}

// streamPayload assembles a built payload's wire form (list fields
// aggregated to counts); nil without a payload.
func (m *EventStreamManager) streamPayload(payload *payload_builder.Payload) *StreamPayload {
	if payload == nil {
		return nil
	}

	data := &StreamPayload{
		BlockHash:         fmt.Sprintf("%#x", payload.BlockHash),
		Build:             payload.Build,
		Candidate:         string(payload.Candidate),
		BuiltAt:           payload.ReadyAt.UnixMilli(),
		InclusionList:     payload.InclusionList,
		ParentBlockHash:   fmt.Sprintf("%#x", payload.Attributes.ParentBlockHash),
		ParentBlockNumber: payload.Attributes.ParentBlockNumber,
		ParentBlockRoot:   fmt.Sprintf("%#x", payload.Attributes.ParentBlockRoot),
		BlockValue:        "0",
		FeeRecipient:      payload.FeeRecipient.Hex(),
	}

	if payload.BlockValue != nil {
		data.BlockValue = payload.BlockValue.String()
	}

	// The beacon parent's slot makes the payload's position in the chain
	// readable; cache-only so event assembly never blocks.
	if m.chainSvc != nil {
		if tracker := m.chainSvc.GetHeadTracker(); tracker != nil {
			if parent, ok := tracker.LookupBlock(payload.Attributes.ParentBlockRoot); ok {
				data.ParentSlot = uint64(parent.Slot)

				if data.ParentBlockNumber == 0 &&
					parent.ExecutionBlockHash == payload.Attributes.ParentBlockHash {
					data.ParentBlockNumber = parent.ExecutionBlockNumber
				}
			}
		}
	}

	if ep := payload.ExecutionPayload; ep != nil {
		data.BlockNumber = ep.BlockNumber
		data.GasLimit = ep.GasLimit
		data.GasUsed = ep.GasUsed
		data.ExtraData = fmt.Sprintf("%#x", ep.ExtraData)
		data.BlobGasUsed = ep.BlobGasUsed
		data.ExcessBlobGas = ep.ExcessBlobGas
		data.NumTransactions = len(ep.Transactions)
		data.NumWithdrawals = len(ep.Withdrawals)

		if ep.BaseFeePerGas != nil {
			data.BaseFeePerGas = ep.BaseFeePerGas.Dec()
		}
	}

	if payload.BlobsBundle != nil {
		data.NumBlobs = len(payload.BlobsBundle.Commitments)
	}

	if reqs := payload.ExecutionRequests; reqs != nil {
		data.NumExecRequests = len(reqs.Deposits) + len(reqs.Withdrawals) +
			len(reqs.Consolidations) + len(reqs.BuilderDeposits) + len(reqs.BuilderExits) +
			len(reqs.ValidatorPQRegistrations) + len(reqs.BuilderPQRegistrations)
	}

	return data
}

func (m *EventStreamManager) handleBidSubmissionEvent(event *p2p_bidder.BidSubmissionEvent) {
	data := BidSubmittedEvent{
		Slot:      uint64(event.Slot),
		BlockHash: fmt.Sprintf("0x%x", event.BlockHash[:]),
		Value:     event.Value,
		BidCount:  event.BidCount,
		Timestamp: time.Now().UnixMilli(),
		Success:   event.Success,
		Error:     event.Error,
		Warning:   event.Warning,
	}

	if event.SignedBid != nil && event.SignedBid.Message != nil {
		bid := event.SignedBid.Message
		data.ExecutionPayment = uint64(bid.ExecutionPayment)
		data.FeeRecipient = fmt.Sprintf("0x%x", bid.FeeRecipient)
		data.GasLimit = bid.GasLimit
		data.BuilderIndex = uint64(bid.BuilderIndex)

		if registry := m.keyRegistry(); registry != nil {
			if key := registry.ByBuilderIndex(uint64(bid.BuilderIndex)); key != nil {
				keyIndex := key.KeyIndex()
				data.KeyIndex = &keyIndex
			}
		}

		data.ParentBlockHash = fmt.Sprintf("0x%x", bid.ParentBlockHash[:])
		data.ParentBlockRoot = fmt.Sprintf("0x%x", bid.ParentBlockRoot[:])
		data.NumBlobCommitments = len(bid.BlobKZGCommitments)
	}

	m.broadcastForSlot(event.Slot, &StreamEvent{
		Type:      EventTypeBidSubmitted,
		Timestamp: time.Now().UnixMilli(),
		Data:      data,
	})

	// Update slot state only on success
	if event.Success {
		m.slotStatesMu.Lock()
		state, ok := m.slotStates[event.Slot]
		if ok {
			state.BidCount = event.BidCount
			state.OurBid = event.Value
		}
		m.slotStatesMu.Unlock()

		m.broadcastSlotState(event.Slot)
	}
}

func (m *EventStreamManager) handleHeadEvent(event *beacon.HeadEvent) {
	// Forward only the first head event per (slot, root); the BN may re-emit
	// the same block and a followup would re-stamp the received time. A new
	// root for the slot (reorg) still passes.
	m.slotStatesMu.Lock()

	roots, ok := m.seenHeadRoots[event.Slot]
	if !ok {
		roots = make(map[phase0.Root]struct{}, 1)
		m.seenHeadRoots[event.Slot] = roots
	}

	if _, seen := roots[event.Block]; seen {
		m.slotStatesMu.Unlock()
		return
	}

	roots[event.Block] = struct{}{}

	// Update slot state - bidding closed
	if state, ok := m.slotStates[event.Slot]; ok {
		state.BidsClosed = true
	} else {
		m.slotStates[event.Slot] = &SlotStateEvent{
			Slot:       uint64(event.Slot),
			BidsClosed: true,
		}
	}
	m.slotStatesMu.Unlock()

	m.broadcastForSlot(event.Slot, &StreamEvent{
		Type:      EventTypeHeadReceived,
		Timestamp: time.Now().UnixMilli(),
		Data: HeadReceivedEvent{
			Slot:       uint64(event.Slot),
			BlockRoot:  fmt.Sprintf("0x%x", event.Block[:]),
			ReceivedAt: time.Now().UnixMilli(),
		},
	})

	m.broadcastSlotState(event.Slot)
}

func (m *EventStreamManager) handleBidEvent(event *beacon.BidEvent) {
	// Determine if this is our own bid. The beacon node echoes our submitted bids
	// back over the SSE stream, so without this they would be shown as external
	// bids. Every managed key counts: with a fleet, a slot's bids carry several
	// different builder indices, all of them ours.
	isOurs := false
	if registry := m.keyRegistry(); registry != nil {
		isOurs = registry.ByBuilderIndex(event.BuilderIndex) != nil
	}

	m.broadcastForSlot(event.Slot, &StreamEvent{
		Type:      EventTypeBidEvent,
		Timestamp: time.Now().UnixMilli(),
		Data: BidStreamEvent{
			Slot:               uint64(event.Slot),
			BuilderIndex:       event.BuilderIndex,
			Value:              event.Value,
			BlockHash:          fmt.Sprintf("0x%x", event.BlockHash[:]),
			IsOurs:             isOurs,
			ReceivedAt:         event.ReceivedAt.UnixMilli(),
			ExecutionPayment:   event.ExecutionPayment,
			FeeRecipient:       fmt.Sprintf("0x%x", event.FeeRecipient[:]),
			GasLimit:           event.GasLimit,
			ParentBlockHash:    fmt.Sprintf("0x%x", event.ParentBlockHash[:]),
			ParentBlockRoot:    fmt.Sprintf("0x%x", event.ParentBlockRoot[:]),
			NumBlobCommitments: len(event.BlobKZGCommitments),
		},
	})

	// Update slot state
	m.slotStatesMu.Lock()
	state, ok := m.slotStates[event.Slot]
	if !ok {
		state = &SlotStateEvent{
			Slot: uint64(event.Slot),
		}
		m.slotStates[event.Slot] = state
	}

	if event.Value > state.HighestBid {
		state.HighestBid = event.Value
	}

	if isOurs {
		state.OurBid = event.Value
		state.BidCount++
		state.HighestBidOurs = event.Value >= state.HighestBid
	}
	m.slotStatesMu.Unlock()

	m.broadcastSlotState(event.Slot)
}

func (m *EventStreamManager) handlePayloadAvailableEvent(event *beacon.PayloadAvailableEvent) {
	// The execution_payload_available event only contains slot and block_root.
	// Fetch the full envelope from the beacon API to get block_hash and builder_index.
	blockRootHex := fmt.Sprintf("0x%x", event.BlockRoot[:])

	streamEvent := PayloadAvailableStreamEvent{
		Slot:       uint64(event.Slot),
		BlockRoot:  blockRootHex,
		ReceivedAt: event.ReceivedAt.UnixMilli(),
	}

	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()

	envelope, err := m.builderSvc.GetCLClient().GetExecutionPayloadEnvelope(ctx, blockRootHex)
	if err == nil {
		fillEnvelopeDetail(&streamEvent.EnvelopeDetail, envelope)
	}

	m.broadcastForSlot(event.Slot, &StreamEvent{
		Type:      EventTypePayloadAvailable,
		Timestamp: time.Now().UnixMilli(),
		Data:      streamEvent,
	})
}

// handleBlockDetail reduces an imported block (full fork-agnostic signed
// block from the head vote tracker's fetch) to the display summary and
// broadcasts it (list fields aggregated to counts).
func (m *EventStreamManager) handleBlockDetail(block *eth2all.SignedBeaconBlock) {
	if block == nil || block.Message == nil || block.Message.Body == nil {
		return
	}

	msg := block.Message
	body := msg.Body

	data := BlockDetailStreamEvent{
		Slot:                   uint64(msg.Slot),
		ProposerIndex:          uint64(msg.ProposerIndex),
		ParentRoot:             fmt.Sprintf("%#x", msg.ParentRoot),
		StateRoot:              fmt.Sprintf("%#x", msg.StateRoot),
		Graffiti:               fmt.Sprintf("%#x", body.Graffiti),
		NumAttestations:        len(body.Attestations),
		NumProposerSlashings:   len(body.ProposerSlashings),
		NumAttesterSlashings:   len(body.AttesterSlashings),
		NumDeposits:            len(body.Deposits),
		NumVoluntaryExits:      len(body.VoluntaryExits),
		NumBLSChanges:          len(body.BLSToExecutionChanges),
		NumBlobCommitments:     len(body.BlobKZGCommitments),
		NumPayloadAttestations: len(body.PayloadAttestations),
		Timestamp:              time.Now().UnixMilli(),
	}

	if body.SyncAggregate != nil {
		for _, b := range body.SyncAggregate.SyncCommitteeBits {
			data.SyncParticipation += mathbits.OnesCount8(b)
		}
	}

	if signedBid := body.SignedExecutionPayloadBid; signedBid != nil && signedBid.Message != nil {
		bid := signedBid.Message
		data.Bid = &BlockDetailBid{
			BuilderIndex:     uint64(bid.BuilderIndex),
			ValueGwei:        uint64(bid.Value),
			ExecutionPayment: uint64(bid.ExecutionPayment),
			BlockHash:        fmt.Sprintf("%#x", bid.BlockHash),
			ParentBlockHash:  fmt.Sprintf("%#x", bid.ParentBlockHash),
			GasLimit:         bid.GasLimit,
			FeeRecipient:     fmt.Sprintf("%#x", bid.FeeRecipient),
			NumBlobKZGs:      len(bid.BlobKZGCommitments),
		}
	}

	if ep := body.ExecutionPayload; ep != nil {
		data.Payload = &BlockDetailPayload{
			BlockNumber:     ep.BlockNumber,
			BlockHash:       fmt.Sprintf("%#x", ep.BlockHash),
			GasLimit:        ep.GasLimit,
			GasUsed:         ep.GasUsed,
			NumTransactions: len(ep.Transactions),
			NumWithdrawals:  len(ep.Withdrawals),
		}
	}

	m.broadcastForSlot(msg.Slot, &StreamEvent{
		Type:      EventTypeBlockDetail,
		Timestamp: time.Now().UnixMilli(),
		Data:      data,
	})
}

// voteCoverageEvent converts a tracker coverage summary to the wire shape.
func voteCoverageEvent(cov *chain.SubnetCoverage) VoteCoverageStreamEvent {
	return VoteCoverageStreamEvent{
		Slots:            cov.Slots,
		Attesters:        cov.Attesters,
		SeenPct:          cov.SeenPct,
		SampledAttesters: cov.SampledAttesters,
		SampledPct:       cov.SampledPct,
		SampledSeenPct:   cov.SampledSeenPct,
		Estimated:        cov.Estimated,
		Low:              cov.Low,
	}
}

func (m *EventStreamManager) handleHeadVoteUpdate(event *chain.HeadVoteUpdate) {
	m.broadcastForSlot(event.Slot, &StreamEvent{
		Type:      EventTypeHeadVotes,
		Timestamp: time.Now().UnixMilli(),
		Data: HeadVotesStreamEvent{
			Slot:             uint64(event.Slot),
			BlockRoot:        fmt.Sprintf("%#x", event.BlockRoot),
			ParticipationPct: roundPct(event.ParticipationPct),
			ParticipationETH: event.ParticipationETH,
			TotalSlotETH:     event.TotalSlotETH,
			VoteCount:        event.VoteCount,
			Estimated:        event.Estimated,
			SampledPct:       roundPct(event.SampledPct),
			ThresholdPct:     event.ThresholdPct,
			ThresholdMet:     event.ThresholdMet,
			Timestamp:        event.Timestamp,
		},
	})
}

func (m *EventStreamManager) broadcastSlotState(slot phase0.Slot) {
	m.slotStatesMu.RLock()
	state, ok := m.slotStates[slot]
	if !ok {
		m.slotStatesMu.RUnlock()
		return
	}
	// Copy to avoid race
	stateCopy := *state
	m.slotStatesMu.RUnlock()

	m.Broadcast(&StreamEvent{
		Type:      EventTypeSlotState,
		Timestamp: time.Now().UnixMilli(),
		Data:      stateCopy,
	})
}

func (m *EventStreamManager) buildStatsResponse() StatsResponse {
	stats := m.builderSvc.GetStats()
	resp := StatsResponse{
		SlotsBuilt:     stats.SlotsBuilt,
		BlocksIncluded: stats.BlocksIncluded,
		BidsSubmitted:  stats.BidsSubmitted,
		BidsWon:        stats.BidsWon,
		TotalPaid:      stats.TotalPaid,
		RevealsSuccess: stats.RevealsSuccess,
		RevealsFailed:  stats.RevealsFailed,
		RevealsSkipped: stats.RevealsSkipped,
	}

	if m.builderAPISvc != nil {
		apiStats := m.builderAPISvc.GetRequestStats()
		resp.BuilderAPIHeadersRequested = apiStats.HeadersRequested
		resp.BuilderAPIBlocksPublished = apiStats.BlocksPublished
		resp.BuilderAPIRegisteredValidators = apiStats.ValidatorCount
	}

	return resp
}

func (m *EventStreamManager) sendStats() {
	resp := m.buildStatsResponse()

	// Only send if stats changed
	m.lastStatsMu.Lock()
	changed := resp != m.lastStats
	if changed {
		m.lastStats = resp
	}
	m.lastStatsMu.Unlock()

	if !changed {
		return
	}

	m.Broadcast(&StreamEvent{
		Type:      EventTypeStats,
		Timestamp: time.Now().UnixMilli(),
		Data:      resp,
	})
}

func (m *EventStreamManager) sendBuilderInfo() {
	info := m.getBuilderInfo()

	// Only send if info changed
	m.lastBuilderInfoMu.Lock()
	changed := info != m.lastBuilderInfo
	if changed {
		m.lastBuilderInfo = info
	}
	m.lastBuilderInfoMu.Unlock()

	if !changed {
		return
	}

	m.Broadcast(&StreamEvent{
		Type:      EventTypeBuilderInfo,
		Timestamp: time.Now().UnixMilli(),
		Data:      info,
	})
}

func (m *EventStreamManager) getBuilderInfo() BuilderInfoEvent {
	info := BuilderInfoEvent{}

	// Builder identity, balance, and pending payments come from the key
	// registry, which exists before Gloas is scheduled (the p2p bidder does not).
	if registry := m.keyRegistry(); registry != nil {
		primary := registry.Primary()
		pubkey := primary.Pubkey()
		info.BuilderPubkey = pubkey.String()
		info.BuilderIndex, _ = primary.BuilderIndex()

		if m.epbsSvc != nil {
			info.IsRegistered = m.epbsSvc.IsRegistered()
		}

		// Get balance and pending payments from chain state
		if m.chainSvc != nil {
			if builderInfo := m.chainSvc.GetBuilderByPubkey(pubkey); builderInfo != nil {
				info.CLBalance = builderInfo.Balance
				info.PendingPayments = builderInfo.PendingPayments
				info.DepositEpoch = builderInfo.DepositEpoch
				info.WithdrawableEpoch = builderInfo.WithdrawableEpoch
			}
		}

		// Apply local balance adjustment (topups + revealed bid deductions since last state refresh)
		if m.payments != nil {
			adjustment := m.payments.GetBalanceAdjustment(primary.KeyIndex())
			adjusted := int64(info.CLBalance) + adjustment
			if adjusted < 0 {
				adjusted = 0
			}

			info.CLBalance = uint64(adjusted)
		}
	}

	// Get wallet info from lifecycle manager
	if m.lifecycleMgr != nil {
		info.LifecycleEnabled = m.lifecycleMgr.IsEnabled()

		if wallet := m.lifecycleMgr.GetWallet(); wallet != nil {
			info.WalletAddress = wallet.Address().Hex()

			if balance, err := wallet.GetBalance(m.ctx); err == nil && balance != nil {
				info.WalletBalance = balance.String()
			}
		}
	}

	// Calculate effective balance (live balance minus unrevealed pending payments)
	if info.CLBalance > info.PendingPayments {
		info.EffectiveBalance = info.CLBalance - info.PendingPayments
	}

	// Fleet totals. On a single-key deployment these equal the primary key's
	// values above; they diverge as soon as the target count grows.
	if registry := m.keyRegistry(); registry != nil {
		aggregate := registry.Aggregate()
		info.KeyCount = uint64(len(registry.Keys()))
		info.KeyTarget = aggregate.Target
		info.KeysActive = aggregate.Active
		info.TotalBalance = aggregate.TotalBalance
		info.TotalPendingPayments = aggregate.TotalPendingPayments
		info.TotalEffective = aggregate.TotalEffective
	}

	return info
}

// keyRegistry returns the managed builder key set (nil only when the WebUI runs
// without one).
func (m *EventStreamManager) keyRegistry() *builder_keys.Registry {
	return m.keys
}

// BroadcastBuilderKeys pushes the current managed key set to all clients.
func (m *EventStreamManager) BroadcastBuilderKeys() {
	registry := m.keyRegistry()
	if registry == nil {
		return
	}

	m.Broadcast(&StreamEvent{
		Type:      EventTypeBuilderKeys,
		Timestamp: time.Now().UnixMilli(),
		Data: BuilderKeysStreamEvent{
			Keys:      registry.States(),
			Aggregate: registry.Aggregate(),
		},
	})
}

func (m *EventStreamManager) getServiceStatus() ServiceStatusEvent {
	regState := "unknown"
	if m.epbsSvc != nil {
		regState = p2p_bidder.RegistrationStateName(m.epbsSvc.GetRegistrationState())
	}

	status := ServiceStatusEvent{
		EPBSAvailable:         m.epbsSvc != nil,
		EPBSEnabled:           m.epbsSvc != nil && m.epbsSvc.IsEnabled(),
		EPBSRegistrationState: regState,
		BuilderAPIAvailable:   m.builderAPISvc != nil,
		BuilderAPIEnabled:     m.builderAPISvc != nil && m.builderAPISvc.IsEnabled(),
		LifecycleAvailable:    m.lifecycleMgr != nil,
		LifecycleEnabled:      m.lifecycleMgr != nil && m.lifecycleMgr.IsEnabled(),
	}

	fillLocalBuildStatus(&status, m.builderSvc)

	return status
}

// sendTxPoolStats broadcasts the pool stats when the pool changed since the
// last broadcast (or unconditionally when force is set).
func (m *EventStreamManager) sendTxPoolStats(force bool) {
	pool := m.builderSvc.TxPool()
	if pool == nil {
		return
	}

	version := pool.Version()

	m.lastTxPoolVersionMu.Lock()
	changed := force || version != m.lastTxPoolVersion
	m.lastTxPoolVersion = version
	m.lastTxPoolVersionMu.Unlock()

	if !changed {
		return
	}

	m.Broadcast(&StreamEvent{
		Type:      EventTypeTxPoolStats,
		Timestamp: time.Now().UnixMilli(),
		Data:      pool.Stats(),
	})
}

// sendLocalBuildStatus broadcasts the local build status when it changed
// since the last broadcast (or unconditionally when force is set).
func (m *EventStreamManager) sendLocalBuildStatus(force bool) {
	status := localBuildStatus(m.builderSvc, m.planVerifier.Load())

	encoded, err := json.Marshal(status)
	if err != nil {
		return
	}

	m.lastLocalBuildStatusMu.Lock()
	changed := force || !bytes.Equal(encoded, m.lastLocalBuildStatus)
	m.lastLocalBuildStatus = encoded
	m.lastLocalBuildStatusMu.Unlock()

	if !changed {
		return
	}

	m.Broadcast(&StreamEvent{
		Type:      EventTypeLocalBuildStatus,
		Timestamp: time.Now().UnixMilli(),
		Data:      status,
	})
}

// BroadcastTxPoolStats pushes the pool stats to every client now.
func (m *EventStreamManager) BroadcastTxPoolStats() {
	m.sendTxPoolStats(true)
}

func (m *EventStreamManager) sendServiceStatus() {
	status := m.getServiceStatus()

	m.lastServiceStatusMu.Lock()
	changed := status != m.lastServiceStatus
	prevRegState := m.lastServiceStatus.EPBSRegistrationState
	if changed {
		m.lastServiceStatus = status
	}
	m.lastServiceStatusMu.Unlock()

	if !changed {
		return
	}

	m.Broadcast(&StreamEvent{
		Type:      EventTypeServiceStatus,
		Timestamp: time.Now().UnixMilli(),
		Data:      status,
	})

	// Emit lifecycle log event when registration state changes
	if prevRegState != "" && prevRegState != status.EPBSRegistrationState {
		m.emitRegistrationStateChange(prevRegState, status.EPBSRegistrationState)
	}
}

// emitRegistrationStateChange emits a lifecycle event when the ePBS registration state transitions.
func (m *EventStreamManager) emitRegistrationStateChange(from, to string) {
	var message string
	var logStatus string

	switch to {
	case "unregistered":
		message = "Builder not registered on beacon chain"
		logStatus = "info"
	case "pending":
		message = "Builder deposit submitted, waiting for beacon chain inclusion"
		logStatus = "info"
	case "pending_finalization":
		message = "Builder deposit included in beacon state, waiting for finalization"
		logStatus = "info"
	case "registered":
		message = "Builder deposit finalized, builder is now active"
		logStatus = "success"
	case "exiting":
		message = "Builder exit initiated, waiting for withdrawable epoch"
		logStatus = "warning"
	case "exited":
		message = "Builder has exited"
		logStatus = "warning"
	case "waiting_gloas":
		message = "Waiting for Gloas fork activation"
		logStatus = "info"
	default:
		message = fmt.Sprintf("Registration state changed: %s -> %s", from, to)
		logStatus = "info"
	}

	m.BroadcastLifecycle("state_change", message, logStatus)
}

// BroadcastServiceStatus broadcasts the current service status.
func (m *EventStreamManager) BroadcastServiceStatus() {
	m.Broadcast(&StreamEvent{
		Type:      EventTypeServiceStatus,
		Timestamp: time.Now().UnixMilli(),
		Data:      m.getServiceStatus(),
	})
}

func (m *EventStreamManager) cleanupOldSlots(currentSlot phase0.Slot) {
	m.slotStatesMu.Lock()
	defer m.slotStatesMu.Unlock()

	const keepSlots = 10

	for slot := range m.slotStates {
		if currentSlot > phase0.Slot(keepSlots) && slot < currentSlot-phase0.Slot(keepSlots) {
			delete(m.slotStates, slot)
		}
	}

	for slot := range m.seenHeadRoots {
		if currentSlot > phase0.Slot(keepSlots) && slot < currentSlot-phase0.Slot(keepSlots) {
			delete(m.seenHeadRoots, slot)
		}
	}
}

// SendInitialState sends the current state to a newly connected client.
// Sends are ctx-aware: if the client disconnects (or shutdown is signalled)
// while the channel buffer is full, the goroutine bails out instead of
// blocking forever. This is what lets the caller safely run this in a
// goroutine alongside the SSE read loop.
func (m *EventStreamManager) SendInitialState(ctx context.Context, ch chan *StreamEvent) {
	send := func(ev *StreamEvent) bool {
		select {
		case ch <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}

	// Send current config
	if !send(&StreamEvent{
		Type:      EventTypeConfig,
		Timestamp: time.Now().UnixMilli(),
		Data:      m.configEventData(),
	}) {
		return
	}

	// Send what is known about the next slot
	if !send(&StreamEvent{
		Type:      EventTypeSlotOutlook,
		Timestamp: time.Now().UnixMilli(),
		Data:      m.buildSlotOutlook(m.builderSvc.GetCurrentSlot() + 1),
	}) {
		return
	}

	// Send the local build status
	if !send(&StreamEvent{
		Type:      EventTypeLocalBuildStatus,
		Timestamp: time.Now().UnixMilli(),
		Data:      localBuildStatus(m.builderSvc, m.planVerifier.Load()),
	}) {
		return
	}

	// Send the pool stats snapshot (when a pool is configured)
	if pool := m.builderSvc.TxPool(); pool != nil {
		if !send(&StreamEvent{
			Type:      EventTypeTxPoolStats,
			Timestamp: time.Now().UnixMilli(),
			Data:      pool.Stats(),
		}) {
			return
		}
	}

	// Send the latest next block estimate (the feed only runs with viewers)
	if estimate := m.lastNextBlock.Load(); estimate != nil {
		if !send(&StreamEvent{
			Type:      EventTypeNextBlock,
			Timestamp: time.Now().UnixMilli(),
			Data:      estimate,
		}) {
			return
		}
	}

	// Send current status
	if !send(&StreamEvent{
		Type:      EventTypeStatus,
		Timestamp: time.Now().UnixMilli(),
		Data: StatusResponse{
			Running:     true,
			CurrentSlot: uint64(m.builderSvc.GetCurrentSlot()),
		},
	}) {
		return
	}

	// Send the managed builder key set
	if registry := m.keyRegistry(); registry != nil {
		if !send(&StreamEvent{
			Type:      EventTypeBuilderKeys,
			Timestamp: time.Now().UnixMilli(),
			Data: BuilderKeysStreamEvent{
				Keys:      registry.States(),
				Aggregate: registry.Aggregate(),
			},
		}) {
			return
		}
	}

	// Send service status
	if !send(&StreamEvent{
		Type:      EventTypeServiceStatus,
		Timestamp: time.Now().UnixMilli(),
		Data:      m.getServiceStatus(),
	}) {
		return
	}

	// Send current attestation subnet coverage
	if m.chainSvc != nil {
		if tracker := m.chainSvc.GetHeadVoteTracker(); tracker != nil {
			cov := tracker.GetSubnetCoverage()
			if !send(&StreamEvent{
				Type:      EventTypeVoteCoverage,
				Timestamp: time.Now().UnixMilli(),
				Data:      voteCoverageEvent(&cov),
			}) {
				return
			}
		}
	}

	// Send current stats
	if !send(&StreamEvent{
		Type:      EventTypeStats,
		Timestamp: time.Now().UnixMilli(),
		Data:      m.buildStatsResponse(),
	}) {
		return
	}

	// Send builder info
	if !send(&StreamEvent{
		Type:      EventTypeBuilderInfo,
		Timestamp: time.Now().UnixMilli(),
		Data:      m.getBuilderInfo(),
	}) {
		return
	}

	// Send genesis and chain spec info
	genesis := m.builderSvc.GetGenesis()
	chainSpec := m.builderSvc.GetChainSpec()

	if genesis != nil && chainSpec != nil {
		if !send(&StreamEvent{
			Type:      "chain_info",
			Timestamp: time.Now().UnixMilli(),
			Data: map[string]any{
				"genesis_time":     genesis.GenesisTime.UnixMilli(),
				"seconds_per_slot": chainSpec.SlotDuration.Milliseconds(),
				"slot_segments":    slotSegmentsInfo(chainSpec),
				"slots_per_epoch":  chainSpec.SlotsPerEpoch,
				"network":          chainSpec.ConfigName,
				"gloas_fork_epoch": gloasForkEpoch(chainSpec),
			},
		}) {
			return
		}
	}

	// Send recent slot states.
	// Snapshot under lock then release before sending: a blocking channel send
	// while holding RLock would wedge handleHeadEvent's Lock() and freeze the
	// entire event-processing goroutine.
	m.slotStatesMu.RLock()
	states := make([]SlotStateEvent, 0, len(m.slotStates))
	for _, state := range m.slotStates {
		states = append(states, *state)
	}
	m.slotStatesMu.RUnlock()

	for _, state := range states {
		if !send(&StreamEvent{
			Type:      EventTypeSlotState,
			Timestamp: time.Now().UnixMilli(),
			Data:      state,
		}) {
			return
		}
	}
}

// EventStream godoc
// @Id eventStream
// @Summary Server-sent event stream
// @Tags Events
// @Description The live event stream of the WebUI (text/event-stream): every
// @Description event is a JSON object with type, timestamp, data and (for
// @Description replayable events) seq. A new connection first receives the
// @Description initial state and a replay of the recent slots.
// @Produce text/event-stream
// @Success 200 {string} string "Event stream"
// @Failure 429 {object} map[string]string "Too many open streams"
// @Router /events [get]
func (h *APIHandler) EventStream(w http.ResponseWriter, r *http.Request) {
	// Check if event stream manager is available
	if h.eventStreamMgr == nil {
		writeError(w, http.StatusServiceUnavailable, "event stream not available")
		return
	}

	// The client IP honours the reverse proxies in front of the API port
	// (the same hop count the /rpc rate limits use).
	var proxyHops uint64
	if h.settingsSvc != nil {
		proxyHops = h.settingsSvc.Load().TxPool.RPCProxyHops
	}

	clientIP := txpoolrpc.ClientIP(r, proxyHops)
	if !h.eventStreamMgr.AcquireStream(clientIP) {
		writeError(w, http.StatusTooManyRequests, "too many open event streams")
		return
	}
	defer h.eventStreamMgr.ReleaseStream(clientIP)

	// Set headers for SSE
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	// Disable proxy buffering (nginx) so events flush immediately to clients.
	w.Header().Set("X-Accel-Buffering", "no")

	// Get the flusher
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	// Flush response headers and a leading comment to the client immediately.
	// This makes nginx parse X-Accel-Buffering before SendInitialState has a chance
	// to block, ensuring buffering is disabled for the rest of the stream.
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	// Register the client. The returned channel comes prefilled with the
	// replay cache (slot-scoped events of the last few slots) so the UI can
	// restore the slot graph and event log instead of starting empty.
	clientCh := h.eventStreamMgr.RegisterClient()
	// RemoveClient closes the channel, so it must run *after* SendInitialState
	// has stopped writing to it. Defers run LIFO, and we install the
	// initial-state wait below — that wait will execute first.
	defer h.eventStreamMgr.RemoveClient(clientCh)

	// Send initial state in a goroutine so the read loop below can drain the
	// channel concurrently. SendInitialState performs blocking sends; if it
	// ran inline and the 32-slot buffer filled (e.g. broadcasts piling on
	// while we're still emitting initial events), the connection would stall
	// before ever reaching the reader.
	initDone := make(chan struct{})
	go func() {
		defer close(initDone)
		h.eventStreamMgr.SendInitialState(r.Context(), clientCh)
	}()
	defer func() { <-initDone }()

	// Heartbeat keeps the connection alive past proxy idle timeouts and ensures
	// regular flushes so any intermediate buffers don't stall the stream.
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	// Stream events
	for {
		select {
		case <-r.Context().Done():
			return

		case <-heartbeat.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()

		case event, ok := <-clientCh:
			if !ok {
				return
			}

			data, err := event.wireBytes()
			if err != nil {
				continue
			}

			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// BroadcastBidSubmitted broadcasts a bid submitted event (success).
func (m *EventStreamManager) BroadcastBidSubmitted(slot uint64, blockHash string, value uint64, bidCount int) {
	m.broadcastForSlot(phase0.Slot(slot), &StreamEvent{
		Type:      EventTypeBidSubmitted,
		Timestamp: time.Now().UnixMilli(),
		Data: BidSubmittedEvent{
			Slot:      slot,
			BlockHash: blockHash,
			Value:     value,
			BidCount:  bidCount,
			Timestamp: time.Now().UnixMilli(),
			Success:   true,
		},
	})

	// Update slot state
	m.slotStatesMu.Lock()
	state, ok := m.slotStates[phase0.Slot(slot)]
	if ok {
		state.BidCount = bidCount
		state.OurBid = value
	}
	m.slotStatesMu.Unlock()

	m.broadcastSlotState(phase0.Slot(slot))
}

// BroadcastBidFailed broadcasts a bid submission failure event.
func (m *EventStreamManager) BroadcastBidFailed(slot uint64, blockHash string, value uint64, bidCount int, errMsg string) {
	m.broadcastForSlot(phase0.Slot(slot), &StreamEvent{
		Type:      EventTypeBidSubmitted,
		Timestamp: time.Now().UnixMilli(),
		Data: BidSubmittedEvent{
			Slot:      slot,
			BlockHash: blockHash,
			Value:     value,
			BidCount:  bidCount,
			Timestamp: time.Now().UnixMilli(),
			Success:   false,
			Error:     errMsg,
		},
	})
}

// BroadcastReveal broadcasts a reveal event (one per attempt, success or failure).
func (m *EventStreamManager) BroadcastReveal(event *payload_bidder.RevealResult) {
	slot := uint64(event.Slot)

	completedAt := time.Now().UnixMilli()
	if !event.CompletedAt.IsZero() {
		completedAt = event.CompletedAt.UnixMilli()
	}

	var startedAt int64
	if !event.StartedAt.IsZero() {
		startedAt = event.StartedAt.UnixMilli()
	}

	data := RevealStreamEvent{
		Slot:        slot,
		Transport:   string(event.Transport),
		Success:     event.Success,
		Skipped:     event.Skipped,
		SkipReason:  event.SkipReason,
		Error:       event.Error,
		Attempt:     event.Attempt,
		MaxAttempts: event.MaxAttempts,
		StartedAt:   startedAt,
		Timestamp:   completedAt,
		Target:      payload_bidder.PublicRevealTarget(event.Target),
	}

	if event.Envelope != nil {
		data.Envelope = &EnvelopeDetail{}
		fillEnvelopeDetail(data.Envelope, event.Envelope)
	}

	m.broadcastForSlot(event.Slot, &StreamEvent{
		Type:      EventTypeReveal,
		Timestamp: time.Now().UnixMilli(),
		Data:      data,
	})

	// A reveal target copy goes out after the slot's reveal succeeded; its
	// outcome never changes whether the slot was revealed.
	if event.Target != "" {
		return
	}

	m.slotStatesMu.Lock()
	state, ok := m.slotStates[event.Slot]
	if ok {
		state.Revealed = event.Success
	}
	m.slotStatesMu.Unlock()

	m.broadcastSlotState(event.Slot)
}

// BroadcastConfigUpdate broadcasts a config update event.
func (m *EventStreamManager) BroadcastConfigUpdate() {
	m.Broadcast(&StreamEvent{
		Type:      EventTypeConfig,
		Timestamp: time.Now().UnixMilli(),
		Data:      m.configEventData(),
	})
}

// BroadcastBuilderAPIGetHeaderReceived broadcasts when a getHeader request is received.
func (m *EventStreamManager) BroadcastBuilderAPIGetHeaderReceived(slot uint64, parentHash, pubkey string) {
	now := time.Now().UnixMilli()
	m.broadcastForSlot(phase0.Slot(slot), &StreamEvent{
		Type:      EventTypeBuilderAPIGetHeaderRcvd,
		Timestamp: now,
		Data: BuilderAPIGetHeaderReceivedEvent{
			Slot:       slot,
			ParentHash: parentHash,
			Pubkey:     pubkey,
			ReceivedAt: now,
		},
	})
}

// BroadcastBuilderAPIGetHeaderDelivered broadcasts when a header is successfully delivered.
func (m *EventStreamManager) BroadcastBuilderAPIGetHeaderDelivered(slot uint64, blockHash, blockValue string) {
	now := time.Now().UnixMilli()
	m.broadcastForSlot(phase0.Slot(slot), &StreamEvent{
		Type:      EventTypeBuilderAPIGetHeaderDlvd,
		Timestamp: now,
		Data: BuilderAPIGetHeaderDeliveredEvent{
			Slot:        slot,
			BlockHash:   blockHash,
			BlockValue:  blockValue,
			DeliveredAt: now,
		},
	})
}

// BroadcastBuilderAPISubmitBlindedReceived broadcasts when a submitBlindedBlock request is received.
func (m *EventStreamManager) BroadcastBuilderAPISubmitBlindedReceived(slot uint64, blockHash string) {
	now := time.Now().UnixMilli()
	m.broadcastForSlot(phase0.Slot(slot), &StreamEvent{
		Type:      EventTypeBuilderAPISubmitBlindedRcvd,
		Timestamp: now,
		Data: BuilderAPISubmitBlindedReceivedEvent{
			Slot:       slot,
			BlockHash:  blockHash,
			ReceivedAt: now,
		},
	})
}

// BroadcastBuilderAPISubmitBlindedDelivered broadcasts when a blinded block is successfully published.
func (m *EventStreamManager) BroadcastBuilderAPISubmitBlindedDelivered(slot uint64, blockHash string) {
	now := time.Now().UnixMilli()
	m.broadcastForSlot(phase0.Slot(slot), &StreamEvent{
		Type:      EventTypeBuilderAPISubmitBlindedDlvd,
		Timestamp: now,
		Data: BuilderAPISubmitBlindedDeliveredEvent{
			Slot:        slot,
			BlockHash:   blockHash,
			DeliveredAt: now,
		},
	})
}

// BroadcastBuilderAPIGetBidReceived broadcasts when a Gloas getExecutionPayloadBid request is received.
func (m *EventStreamManager) BroadcastBuilderAPIGetBidReceived(slot uint64, parentHash, pubkey string) {
	now := time.Now().UnixMilli()
	m.broadcastForSlot(phase0.Slot(slot), &StreamEvent{
		Type:      EventTypeBuilderAPIGetBidRcvd,
		Timestamp: now,
		Data: BuilderAPIGetBidReceivedEvent{
			Slot:       slot,
			ParentHash: parentHash,
			Pubkey:     pubkey,
			ReceivedAt: now,
		},
	})
}

// BroadcastBuilderAPIGetBidDelivered broadcasts when a Gloas execution payload bid is delivered.
func (m *EventStreamManager) BroadcastBuilderAPIGetBidDelivered(slot uint64, blockHash, blockValue string) {
	now := time.Now().UnixMilli()
	m.broadcastForSlot(phase0.Slot(slot), &StreamEvent{
		Type:      EventTypeBuilderAPIGetBidDlvd,
		Timestamp: now,
		Data: BuilderAPIGetBidDeliveredEvent{
			Slot:        slot,
			BlockHash:   blockHash,
			BlockValue:  blockValue,
			DeliveredAt: now,
		},
	})
}

// BroadcastBuilderAPISubmitBlockReceived broadcasts when a Gloas submitSignedBeaconBlock request is received.
func (m *EventStreamManager) BroadcastBuilderAPISubmitBlockReceived(slot uint64, blockHash string) {
	now := time.Now().UnixMilli()
	m.broadcastForSlot(phase0.Slot(slot), &StreamEvent{
		Type:      EventTypeBuilderAPISubmitBlockRcvd,
		Timestamp: now,
		Data: BuilderAPISubmitBlockReceivedEvent{
			Slot:       slot,
			BlockHash:  blockHash,
			ReceivedAt: now,
		},
	})
}

// BroadcastBuilderAPISubmitBlockDelivered broadcasts when a Gloas envelope is successfully published.
func (m *EventStreamManager) BroadcastBuilderAPISubmitBlockDelivered(slot uint64, blockHash string) {
	now := time.Now().UnixMilli()
	m.broadcastForSlot(phase0.Slot(slot), &StreamEvent{
		Type:      EventTypeBuilderAPISubmitBlockDlvd,
		Timestamp: now,
		Data: BuilderAPISubmitBlockDeliveredEvent{
			Slot:        slot,
			BlockHash:   blockHash,
			DeliveredAt: now,
		},
	})
}

// BroadcastBidWon broadcasts a bid won event when one of our blocks is seen
// included at the head (fed by the inclusion tracker's won-block record).
func (m *EventStreamManager) BroadcastBidWon(wonBlock *payload_bidder.WonBlock) {
	m.broadcastForSlot(phase0.Slot(wonBlock.Slot), &StreamEvent{
		Type:      EventTypeBidWon,
		Timestamp: time.Now().UnixMilli(),
		Data: BidWonStreamEvent{
			Slot:            wonBlock.Slot,
			BlockHash:       wonBlock.BlockHash,
			NumTransactions: wonBlock.NumTransactions,
			NumPrivateTxs:   wonBlock.NumPrivateTxs,
			NumBlobs:        wonBlock.NumBlobs,
			ValueETH:        wonBlock.ValueETH,
			ValueWei:        wonBlock.ValueWei,
			Timestamp:       wonBlock.Timestamp,
		},
	})
}

// BroadcastLifecycle broadcasts a lifecycle event (deposit, exit, state change, etc.).
// Lifecycle events have no slot of their own; they are tagged with the
// current slot so they participate in the connect-time replay of the event
// log alongside the slot-scoped events.
func (m *EventStreamManager) BroadcastLifecycle(action, message, status string) {
	m.broadcastForSlot(m.builderSvc.GetCurrentSlot(), &StreamEvent{
		Type:      EventTypeLifecycle,
		Timestamp: time.Now().UnixMilli(),
		Data: LifecycleStreamEvent{
			Action:  action,
			Message: message,
			Status:  status,
		},
	})
}

// slotSegmentInfo is one segment of the slot timeline on the chain_info
// event: the frontend maps slots and times through these cutoffs.
type slotSegmentInfo struct {
	Epoch      uint64 `json:"epoch"`
	Slot       uint64 `json:"slot"`
	OffsetMs   int64  `json:"offset_ms"`
	DurationMs int64  `json:"duration_ms"`
}

// slotSegmentsInfo returns the chain's slot timeline, genesis segment first.
func slotSegmentsInfo(spec *chain.ChainSpec) []slotSegmentInfo {
	segments := spec.SlotSegments()
	out := make([]slotSegmentInfo, 0, len(segments))

	for _, segment := range segments {
		out = append(out, slotSegmentInfo{
			Epoch:      uint64(segment.Epoch),
			Slot:       uint64(segment.Slot),
			OffsetMs:   segment.Offset.Milliseconds(),
			DurationMs: segment.Duration.Milliseconds(),
		})
	}

	return out
}

// gloasForkEpoch returns the scheduled Gloas fork epoch, or nil when the
// network has not scheduled Gloas.
func gloasForkEpoch(spec *chain.ChainSpec) *uint64 {
	for _, fork := range spec.ForkSchedule {
		if fork.Fork == version.DataVersionGloas {
			epoch := uint64(fork.Epoch)
			return &epoch
		}
	}

	return nil
}
