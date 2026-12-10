// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	ibsignals "github.com/dsx-ai-factory/health-validation/collect/signals/infiniband"
)

// File names and counter units follow GPUd's InfiniBand class collector.
var paths = map[string]string{
	ibsignals.FirmwareVersion.ID():                 "fw_ver",
	ibsignals.BoardID.ID():                         "board_id",
	ibsignals.HCAType.ID():                         "hca_type",
	ibsignals.PhysicalPort.ID():                    "device/uevent",
	ibsignals.PhysicalFunctionPCIAddress.ID():      "device/physfn",
	ibsignals.State.ID():                           "state",
	ibsignals.StateName.ID():                       "state",
	ibsignals.PhysicalState.ID():                   "phys_state",
	ibsignals.PhysicalStateName.ID():               "phys_state",
	ibsignals.LinkLayer.ID():                       "link_layer",
	ibsignals.Rate.ID():                            "rate",
	ibsignals.RateGbps.ID():                        "rate",
	ibsignals.ExcessiveBufferOverrunErrors.ID():    "counters/excessive_buffer_overrun_errors",
	ibsignals.LinkDowned.ID():                      "counters/link_downed",
	ibsignals.LinkErrorRecovery.ID():               "counters/link_error_recovery",
	ibsignals.LocalLinkIntegrityErrors.ID():        "counters/local_link_integrity_errors",
	ibsignals.MulticastRcvPackets.ID():             "counters/multicast_rcv_packets",
	ibsignals.MulticastXmitPackets.ID():            "counters/multicast_xmit_packets",
	ibsignals.PortRcvConstraintErrors.ID():         "counters/port_rcv_constraint_errors",
	ibsignals.PortRcvData.ID():                     "counters/port_rcv_data",
	ibsignals.PortRcvDiscards.ID():                 "counters/port_rcv_discards",
	ibsignals.PortRcvErrors.ID():                   "counters/port_rcv_errors",
	ibsignals.PortRcvPackets.ID():                  "counters/port_rcv_packets",
	ibsignals.PortRcvRemotePhysicalErrors.ID():     "counters/port_rcv_remote_physical_errors",
	ibsignals.PortRcvSwitchRelayErrors.ID():        "counters/port_rcv_switch_relay_errors",
	ibsignals.PortXmitConstraintErrors.ID():        "counters/port_xmit_constraint_errors",
	ibsignals.PortXmitData.ID():                    "counters/port_xmit_data",
	ibsignals.PortXmitDiscards.ID():                "counters/port_xmit_discards",
	ibsignals.PortXmitPackets.ID():                 "counters/port_xmit_packets",
	ibsignals.PortXmitWait.ID():                    "counters/port_xmit_wait",
	ibsignals.SymbolError.ID():                     "counters/symbol_error",
	ibsignals.UnicastRcvPackets.ID():               "counters/unicast_rcv_packets",
	ibsignals.UnicastXmitPackets.ID():              "counters/unicast_xmit_packets",
	ibsignals.VL15Dropped.ID():                     "counters/VL15_dropped",
	ibsignals.HardwareDuplicateRequest.ID():        "hw_counters/duplicate_request",
	ibsignals.HardwareImpliedNakSeqErr.ID():        "hw_counters/implied_nak_seq_err",
	ibsignals.HardwareLifespan.ID():                "hw_counters/lifespan",
	ibsignals.HardwareLocalAckTimeoutErr.ID():      "hw_counters/local_ack_timeout_err",
	ibsignals.HardwareNpCnpSent.ID():               "hw_counters/np_cnp_sent",
	ibsignals.HardwareNpEcnMarkedRocePackets.ID():  "hw_counters/np_ecn_marked_roce_packets",
	ibsignals.HardwareOutOfBuffer.ID():             "hw_counters/out_of_buffer",
	ibsignals.HardwareOutOfSequence.ID():           "hw_counters/out_of_sequence",
	ibsignals.HardwarePacketSeqErr.ID():            "hw_counters/packet_seq_err",
	ibsignals.HardwareReqCqeError.ID():             "hw_counters/req_cqe_error",
	ibsignals.HardwareReqCqeFlushError.ID():        "hw_counters/req_cqe_flush_error",
	ibsignals.HardwareReqRemoteAccessErrors.ID():   "hw_counters/req_remote_access_errors",
	ibsignals.HardwareReqRemoteInvalidRequest.ID(): "hw_counters/req_remote_invalid_request",
	ibsignals.HardwareRespCqeError.ID():            "hw_counters/resp_cqe_error",
	ibsignals.HardwareRespCqeFlushError.ID():       "hw_counters/resp_cqe_flush_error",
	ibsignals.HardwareRespLocalLengthError.ID():    "hw_counters/resp_local_length_error",
	ibsignals.HardwareRespRemoteAccessErrors.ID():  "hw_counters/resp_remote_access_errors",
	ibsignals.HardwareRnrNakRetryErr.ID():          "hw_counters/rnr_nak_retry_err",
	ibsignals.HardwareRoceAdpRetrans.ID():          "hw_counters/roce_adp_retrans",
	ibsignals.HardwareRoceAdpRetransTo.ID():        "hw_counters/roce_adp_retrans_to",
	ibsignals.HardwareRoceSlowRestart.ID():         "hw_counters/roce_slow_restart",
	ibsignals.HardwareRoceSlowRestartCnps.ID():     "hw_counters/roce_slow_restart_cnps",
	ibsignals.HardwareRoceSlowRestartTrans.ID():    "hw_counters/roce_slow_restart_trans",
	ibsignals.HardwareRpCnpHandled.ID():            "hw_counters/rp_cnp_handled",
	ibsignals.HardwareRpCnpIgnored.ID():            "hw_counters/rp_cnp_ignored",
	ibsignals.HardwareRxAtomicRequests.ID():        "hw_counters/rx_atomic_requests",
	ibsignals.HardwareRxDctConnect.ID():            "hw_counters/rx_dct_connect",
	ibsignals.HardwareRxIcrcEncapsulated.ID():      "hw_counters/rx_icrc_encapsulated",
	ibsignals.HardwareRxReadRequests.ID():          "hw_counters/rx_read_requests",
	ibsignals.HardwareRxWriteRequests.ID():         "hw_counters/rx_write_requests",
}

func parse(definition collect.Signal, raw string) (*observation.Value, error) {
	raw = strings.TrimSpace(raw)
	switch definition {
	case ibsignals.PhysicalPort:
		raw = pciSlotName(raw)
		if raw == "" {
			return nil, fmt.Errorf("missing PCI_SLOT_NAME")
		}
		fallthrough
	case ibsignals.PhysicalFunctionPCIAddress:
		address, err := observation.CanonicalPCIAddress(raw)
		if err != nil {
			return nil, fmt.Errorf("PCI address %q: %w", raw, err)
		}
		return &observation.Value{Kind: &observation.Value_StringValue{StringValue: address}}, nil
	case ibsignals.LinkLayer, ibsignals.FirmwareVersion, ibsignals.BoardID, ibsignals.HCAType:
		return &observation.Value{Kind: &observation.Value_StringValue{StringValue: raw}}, nil
	case ibsignals.State, ibsignals.PhysicalState, ibsignals.StateName, ibsignals.PhysicalStateName:
		id, name, err := parseState(raw)
		if err != nil {
			return nil, err
		}
		if definition == ibsignals.StateName || definition == ibsignals.PhysicalStateName {
			return &observation.Value{Kind: &observation.Value_StringValue{StringValue: name}}, nil
		}
		return &observation.Value{Kind: &observation.Value_IntValue{IntValue: int64(id)}}, nil
	case ibsignals.Rate, ibsignals.RateGbps:
		gbps, rate, err := parseRate(raw)
		if err != nil {
			return nil, err
		}
		if definition == ibsignals.RateGbps {
			return &observation.Value{Kind: &observation.Value_DoubleValue{DoubleValue: gbps}}, nil
		}
		if rate > math.MaxInt64 {
			return nil, fmt.Errorf("port rate exceeds int64")
		}
		return &observation.Value{Kind: &observation.Value_IntValue{IntValue: int64(rate)}}, nil
	}
	value, err := strconv.ParseUint(raw, 0, 64)
	if err != nil {
		return nil, err
	}
	multiplier := uint64(1)
	if definition == ibsignals.PortRcvData || definition == ibsignals.PortXmitData {
		multiplier = 4
	}
	// Preserve the signed wire representation for previously supported values.
	if value > math.MaxUint64/multiplier {
		return nil, fmt.Errorf("counter %q exceeds uint64 after unit conversion", raw)
	}
	value *= multiplier
	if value > math.MaxInt64 {
		return &observation.Value{Kind: &observation.Value_UintValue{UintValue: value}}, nil
	}
	return &observation.Value{Kind: &observation.Value_IntValue{IntValue: int64(value)}}, nil
}

// pciSlotName extracts the BDF from a PCI function's uevent.
func pciSlotName(uevent string) string {
	for line := range strings.SplitSeq(uevent, "\n") {
		if slot, ok := strings.CutPrefix(line, "PCI_SLOT_NAME="); ok {
			return slot
		}
	}
	return ""
}
