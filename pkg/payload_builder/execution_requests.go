package payload_builder

import (
	"encoding/binary"
	"fmt"

	"github.com/ethpandaops/go-eth-engine-client/spec/prague"
	"github.com/ethpandaops/go-eth2-client/spec/bellatrix"
	"github.com/ethpandaops/go-eth2-client/spec/electra"
	"github.com/ethpandaops/go-eth2-client/spec/gloas"
	"github.com/ethpandaops/go-eth2-client/spec/heze"
	"github.com/ethpandaops/go-eth2-client/spec/phase0"
	"github.com/ethpandaops/go-eth2-client/spec/version"

	eth2all "github.com/ethpandaops/go-eth2-client/spec/all"
)

const (
	depositRequestType        = 0x00
	withdrawalRequestType     = 0x01
	consolidationRequestType  = 0x02
	builderDepositRequestType = 0x03 // EIP-8282, Gloas+
	builderExitRequestType    = 0x04 // EIP-8282, Gloas+
	validatorPQRequestType    = 0x05 // EIP-8483, Heze+
	builderPQRequestType      = 0x06 // EIP-8483, Heze+

	depositRequestSize        = 192 // 48 + 32 + 8 + 96 + 8
	withdrawalRequestSize     = 76  // 20 + 48 + 8
	consolidationRequestSize  = 116 // 20 + 48 + 48
	builderDepositRequestSize = 184 // 48 + 32 + 8 + 96
	builderExitRequestSize    = 68  // 20 + 48
	validatorPQRequestSize    = 150 // 20 + 48 + 80 + 2
	builderPQRequestSize      = 108 // 20 + 48 + 40
)

// ParseExecutionRequests decodes raw EIP-7685 execution request bytes from the
// Engine API into a versioned eth2all.ExecutionRequests.
//
// Each element in raw is: [type_prefix_byte || request_1 || request_2 || ...]
// where all requests of the same type are concatenated after a single prefix byte.
// Builder deposit (0x03) and builder exit (0x04) requests are only valid from Gloas onwards,
// validator (0x05) and builder (0x06) PQ registrations from Heze onwards.
func ParseExecutionRequests(raw []prague.ExecutionRequest, dataVersion version.DataVersion) (*eth2all.ExecutionRequests, error) {
	// All lists are initialized to empty (non-nil) slices so JSON marshalling
	// emits `[]` rather than `null`. Strict SSZ-JSON consumers (e.g. Lodestar's
	// @chainsafe/ssz) reject `null` list fields with "JSON is not an array".
	result := &eth2all.ExecutionRequests{
		Version:         dataVersion,
		Deposits:        make([]*electra.DepositRequest, 0),
		Withdrawals:     make([]*electra.WithdrawalRequest, 0),
		Consolidations:  make([]*electra.ConsolidationRequest, 0),
		BuilderDeposits: make([]*gloas.BuilderDepositRequest, 0),
		BuilderExits:    make([]*gloas.BuilderExitRequest, 0),

		ValidatorPQRegistrations: make([]*heze.ValidatorPQRegistrationRequest, 0),
		BuilderPQRegistrations:   make([]*heze.BuilderPQRegistrationRequest, 0),
	}

	for i, entry := range raw {
		if len(entry) == 0 {
			return nil, fmt.Errorf("execution request %d: empty entry", i)
		}

		reqType := entry[0]
		data := entry[1:]

		// An entry with only the type prefix and no data means zero requests of
		// that type — skip it (matches go-ethereum's CalcRequestsHash behavior).
		if len(data) == 0 {
			continue
		}

		switch reqType {
		case depositRequestType:
			deposits, err := parseDepositRequests(data)
			if err != nil {
				return nil, fmt.Errorf("execution request %d: %w", i, err)
			}
			result.Deposits = deposits

		case withdrawalRequestType:
			withdrawals, err := parseWithdrawalRequests(data)
			if err != nil {
				return nil, fmt.Errorf("execution request %d: %w", i, err)
			}
			result.Withdrawals = withdrawals

		case consolidationRequestType:
			consolidations, err := parseConsolidationRequests(data)
			if err != nil {
				return nil, fmt.Errorf("execution request %d: %w", i, err)
			}
			result.Consolidations = consolidations

		case builderDepositRequestType:
			if dataVersion < version.DataVersionGloas {
				return nil, fmt.Errorf("execution request %d: builder deposit request not valid before Gloas", i)
			}
			builderDeposits, err := parseBuilderDepositRequests(data)
			if err != nil {
				return nil, fmt.Errorf("execution request %d: %w", i, err)
			}
			result.BuilderDeposits = builderDeposits

		case builderExitRequestType:
			if dataVersion < version.DataVersionGloas {
				return nil, fmt.Errorf("execution request %d: builder exit request not valid before Gloas", i)
			}
			builderExits, err := parseBuilderExitRequests(data)
			if err != nil {
				return nil, fmt.Errorf("execution request %d: %w", i, err)
			}
			result.BuilderExits = builderExits

		case validatorPQRequestType:
			if dataVersion < version.DataVersionHeze {
				return nil, fmt.Errorf("execution request %d: validator PQ registration not valid before Heze", i)
			}
			registrations, err := parseValidatorPQRegistrations(data)
			if err != nil {
				return nil, fmt.Errorf("execution request %d: %w", i, err)
			}
			result.ValidatorPQRegistrations = registrations

		case builderPQRequestType:
			if dataVersion < version.DataVersionHeze {
				return nil, fmt.Errorf("execution request %d: builder PQ registration not valid before Heze", i)
			}
			registrations, err := parseBuilderPQRegistrations(data)
			if err != nil {
				return nil, fmt.Errorf("execution request %d: %w", i, err)
			}
			result.BuilderPQRegistrations = registrations

		default:
			return nil, fmt.Errorf("execution request %d: unknown type 0x%02x", i, reqType)
		}
	}

	return result, nil
}

func parseDepositRequests(data []byte) ([]*electra.DepositRequest, error) {
	if len(data)%depositRequestSize != 0 {
		return nil, fmt.Errorf("deposit requests: length %d not divisible by %d", len(data), depositRequestSize)
	}

	count := len(data) / depositRequestSize
	deposits := make([]*electra.DepositRequest, count)

	for i := range count {
		d := data[i*depositRequestSize : (i+1)*depositRequestSize]

		var pubkey phase0.BLSPubKey
		copy(pubkey[:], d[0:48])

		withdrawalCreds := make([]byte, 32)
		copy(withdrawalCreds, d[48:80])

		amount := phase0.Gwei(binary.LittleEndian.Uint64(d[80:88]))

		var sig phase0.BLSSignature
		copy(sig[:], d[88:184])

		index := binary.LittleEndian.Uint64(d[184:192])

		deposits[i] = &electra.DepositRequest{
			Pubkey:                pubkey,
			WithdrawalCredentials: withdrawalCreds,
			Amount:                amount,
			Signature:             sig,
			Index:                 index,
		}
	}

	return deposits, nil
}

func parseWithdrawalRequests(data []byte) ([]*electra.WithdrawalRequest, error) {
	if len(data)%withdrawalRequestSize != 0 {
		return nil, fmt.Errorf("withdrawal requests: length %d not divisible by %d", len(data), withdrawalRequestSize)
	}

	count := len(data) / withdrawalRequestSize
	withdrawals := make([]*electra.WithdrawalRequest, count)

	for i := range count {
		d := data[i*withdrawalRequestSize : (i+1)*withdrawalRequestSize]

		var addr bellatrix.ExecutionAddress
		copy(addr[:], d[0:20])

		var pubkey phase0.BLSPubKey
		copy(pubkey[:], d[20:68])

		amount := phase0.Gwei(binary.LittleEndian.Uint64(d[68:76]))

		withdrawals[i] = &electra.WithdrawalRequest{
			SourceAddress:   addr,
			ValidatorPubkey: pubkey,
			Amount:          amount,
		}
	}

	return withdrawals, nil
}

func parseConsolidationRequests(data []byte) ([]*electra.ConsolidationRequest, error) {
	if len(data)%consolidationRequestSize != 0 {
		return nil, fmt.Errorf("consolidation requests: length %d not divisible by %d", len(data), consolidationRequestSize)
	}

	count := len(data) / consolidationRequestSize
	consolidations := make([]*electra.ConsolidationRequest, count)

	for i := range count {
		d := data[i*consolidationRequestSize : (i+1)*consolidationRequestSize]

		var addr bellatrix.ExecutionAddress
		copy(addr[:], d[0:20])

		var sourcePubkey phase0.BLSPubKey
		copy(sourcePubkey[:], d[20:68])

		var targetPubkey phase0.BLSPubKey
		copy(targetPubkey[:], d[68:116])

		consolidations[i] = &electra.ConsolidationRequest{
			SourceAddress: addr,
			SourcePubkey:  sourcePubkey,
			TargetPubkey:  targetPubkey,
		}
	}

	return consolidations, nil
}

func parseBuilderDepositRequests(data []byte) ([]*gloas.BuilderDepositRequest, error) {
	if len(data)%builderDepositRequestSize != 0 {
		return nil, fmt.Errorf("builder deposit requests: length %d not divisible by %d", len(data), builderDepositRequestSize)
	}

	count := len(data) / builderDepositRequestSize
	deposits := make([]*gloas.BuilderDepositRequest, count)

	for i := range count {
		d := data[i*builderDepositRequestSize : (i+1)*builderDepositRequestSize]

		var pubkey phase0.BLSPubKey
		copy(pubkey[:], d[0:48])

		withdrawalCreds := make([]byte, 32)
		copy(withdrawalCreds, d[48:80])

		amount := phase0.Gwei(binary.LittleEndian.Uint64(d[80:88]))

		var sig phase0.BLSSignature
		copy(sig[:], d[88:184])

		deposits[i] = &gloas.BuilderDepositRequest{
			Pubkey:                pubkey,
			WithdrawalCredentials: withdrawalCreds,
			Amount:                amount,
			Signature:             sig,
		}
	}

	return deposits, nil
}

func parseBuilderExitRequests(data []byte) ([]*gloas.BuilderExitRequest, error) {
	if len(data)%builderExitRequestSize != 0 {
		return nil, fmt.Errorf("builder exit requests: length %d not divisible by %d", len(data), builderExitRequestSize)
	}

	count := len(data) / builderExitRequestSize
	exits := make([]*gloas.BuilderExitRequest, count)

	for i := range count {
		d := data[i*builderExitRequestSize : (i+1)*builderExitRequestSize]

		var addr bellatrix.ExecutionAddress
		copy(addr[:], d[0:20])

		var pubkey phase0.BLSPubKey
		copy(pubkey[:], d[20:68])

		exits[i] = &gloas.BuilderExitRequest{
			SourceAddress: addr,
			Pubkey:        pubkey,
		}
	}

	return exits, nil
}

func parseValidatorPQRegistrations(data []byte) ([]*heze.ValidatorPQRegistrationRequest, error) {
	if len(data)%validatorPQRequestSize != 0 {
		return nil, fmt.Errorf("validator PQ registrations: length %d not divisible by %d", len(data), validatorPQRequestSize)
	}

	registrations := make([]*heze.ValidatorPQRegistrationRequest, len(data)/validatorPQRequestSize)

	for i := range registrations {
		d := data[i*validatorPQRequestSize : (i+1)*validatorPQRequestSize]

		registration := &heze.ValidatorPQRegistrationRequest{
			SweepThreshold: binary.LittleEndian.Uint16(d[148:150]),
		}
		copy(registration.SourceAddress[:], d[0:20])
		copy(registration.ValidatorPubkey[:], d[20:68])
		copy(registration.PQData[:], d[68:148])

		registrations[i] = registration
	}

	return registrations, nil
}

func parseBuilderPQRegistrations(data []byte) ([]*heze.BuilderPQRegistrationRequest, error) {
	if len(data)%builderPQRequestSize != 0 {
		return nil, fmt.Errorf("builder PQ registrations: length %d not divisible by %d", len(data), builderPQRequestSize)
	}

	registrations := make([]*heze.BuilderPQRegistrationRequest, len(data)/builderPQRequestSize)

	for i := range registrations {
		d := data[i*builderPQRequestSize : (i+1)*builderPQRequestSize]

		registration := &heze.BuilderPQRegistrationRequest{}
		copy(registration.SourceAddress[:], d[0:20])
		copy(registration.BuilderPubkey[:], d[20:68])
		copy(registration.PQData[:], d[68:108])

		registrations[i] = registration
	}

	return registrations, nil
}
