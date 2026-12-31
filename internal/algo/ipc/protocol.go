// Package algoipc defines binary framing protocols, message types, and control payload
// layouts used for IPC between the Zhulong host and algorithm runner processes.
package algoipc

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// IpcHeaderSize is the fixed size in bytes of the 16-byte binary IPC header.
	IpcHeaderSize = 16

	// IpcMagic matches native IPC_MAGIC ('ZHLG' = 0x5A484C47).
	IpcMagic uint32 = 0x5A484C47
	// IpcVersion matches native IPC_VERSION = 1.
	IpcVersion uint16 = 1

	// MaxIpcPayloadSize mirrors native ipc_protocol.hpp's MAX_IPC_PAYLOAD_SIZE.
	// Both the send path (EncodeIpcMessage) and the receive path (DecodeIpcHeader)
	// must reject payloads beyond this limit.
	MaxIpcPayloadSize = 64 * 1024

	// FailureStageBrokerConnect marks a runner that exited because it could not
	// connect to at least one frame broker socket.
	FailureStageBrokerConnect = "connect"

	// FailureStageBrokerLost marks a runner whose frame broker connection dropped
	// while it was running. The skeleton already emits it as
	// {"stage":"broker_disconnected"} (native/sdk/src/algo_main.cpp) and then exits
	// cleanly, so the exit code alone cannot tell this apart from a plugin crash.
	//
	// For the host's recovery policy it is the same situation as
	// FailureStageBrokerConnect: a dependency disappeared, the package did not
	// misbehave.
	FailureStageBrokerLost = "broker_disconnected"

	// FailureStageWorkerException marks a runner that exited because one per-stream
	// worker thread failed (uncaught exception inside the package skeleton itself).
	// The skeleton catches it at the thread boundary instead of letting std::terminate
	// abort with SIGABRT, so the host still gets a stage record and an exit code it
	// can back off on.
	FailureStageWorkerException = "worker_exception"

	// FailureStageWorkerStalled marks a runner that exited because one per-stream
	// worker stopped making progress (stuck inside process()) and the skeleton's
	// watchdog ended the process so the host could restart it.
	FailureStageWorkerStalled = "worker_stalled"

	// RunnerExitBrokerUnavailable is the runner's exit code for a failed broker connect.
	RunnerExitBrokerUnavailable = 5

	// RunnerExitWorkerCrashed is the runner's exit code when a per-stream worker
	// failed with an uncaught C++ exception.
	//
	// ⚠️ Must equal kExitWorkerCrashed in native/sdk/src/internal/worker_guard.hpp;
	// TestRunnerExitCodeMatchesNativeSkeleton in internal/algo/catalog enforces it.
	RunnerExitWorkerCrashed = 9

	// RunnerExitWorkerStalled is the runner's exit code when a per-stream worker
	// stopped making progress. Deliberately distinct from 9: a crash is
	// deterministic (same build usually reproduces, leading to CRASH_LOOP and a
	// version rollback), while a stall is often recoverable by a restart.
	//
	// ⚠️ Must equal kExitWorkerStalled in native/sdk/src/internal/stall_watch.hpp;
	// TestRunnerExitCodeMatchesNativeSkeleton in internal/algo/catalog enforces it.
	RunnerExitWorkerStalled = 10

	// MsgResult is the inference result egress message type (Runner -> Broker/Go).
	MsgResult uint16 = 7

	// Gallery IPC Message Types (synchronized with native MessageType in ipc_protocol.hpp).
	MsgGallerySync   uint16 = 10
	MsgGalleryUpsert uint16 = 11
	MsgGalleryDelete uint16 = 12
	MsgGalleryAck    uint16 = 13

	// MsgTaskConfig delivers the per-stream algorithm configuration (the host's
	// task_algorithms.config_json) to the runner. Payload layout lives in
	// native/src/algorithm/ipc/ipc_protocol.hpp (TaskConfigMsg): a 68-byte header
	// followed by raw UTF-8 JSON that the algorithm parses itself.
	MsgTaskConfig uint16 = 14
	// MsgTaskRegions carries the host-owned full-frame region JSON, with the same framing.
	MsgTaskRegions uint16 = 15

	taskConfigAlgorithmIDMaxBytes = 64
	// TaskConfigHeaderSize is the fixed prefix every MSG_TASK_CONFIG payload starts with.
	// It is sizeof(zhulong::ipc::TaskConfigMsg) in native/src/algorithm/ipc/ipc_protocol.hpp:
	// a uint32 length followed by a 64-byte algorithm id.
	TaskConfigHeaderSize = 4 + taskConfigAlgorithmIDMaxBytes
)

// ErrIpcPayloadTooLarge is returned when a payload exceeds MaxIpcPayloadSize.
var ErrIpcPayloadTooLarge = errors.New("IPC payload exceeds the 64KB protocol limit")

// IpcHeader models the 16-byte fixed-size IPC header.
type IpcHeader struct {
	Magic       uint32
	MsgType     uint16
	Version     uint16
	PayloadSize uint32
	Sequence    uint32
}

// EncodeIpcMessage frames a payload with a 16-byte binary header.
// It returns ErrIpcPayloadTooLarge if the payload exceeds MaxIpcPayloadSize.
func EncodeIpcMessage(msgType uint16, seq uint32, payload []byte) ([]byte, error) {
	if len(payload) > MaxIpcPayloadSize {
		return nil, fmt.Errorf("%w: got %d bytes", ErrIpcPayloadTooLarge, len(payload))
	}
	buf := make([]byte, IpcHeaderSize+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], IpcMagic)
	binary.LittleEndian.PutUint16(buf[4:6], msgType)
	binary.LittleEndian.PutUint16(buf[6:8], IpcVersion)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(len(payload)))
	binary.LittleEndian.PutUint32(buf[12:16], seq)
	if len(payload) > 0 {
		copy(buf[IpcHeaderSize:], payload)
	}
	return buf, nil
}

// DecodeIpcHeader parses a 16-byte header from a byte slice.
func DecodeIpcHeader(data []byte) (*IpcHeader, error) {
	if len(data) < IpcHeaderSize {
		return nil, errors.New("insufficient data for IPC header")
	}
	hdr := &IpcHeader{
		Magic:       binary.LittleEndian.Uint32(data[0:4]),
		MsgType:     binary.LittleEndian.Uint16(data[4:6]),
		Version:     binary.LittleEndian.Uint16(data[6:8]),
		PayloadSize: binary.LittleEndian.Uint32(data[8:12]),
		Sequence:    binary.LittleEndian.Uint32(data[12:16]),
	}
	if hdr.Magic != IpcMagic {
		return nil, fmt.Errorf("invalid magic 0x%X (expected 0x%X)", hdr.Magic, IpcMagic)
	}
	if hdr.Version != IpcVersion {
		return nil, fmt.Errorf("unsupported IPC version %d (expected %d)", hdr.Version, IpcVersion)
	}
	if hdr.PayloadSize > MaxIpcPayloadSize {
		return nil, fmt.Errorf("%w: declared size %d", ErrIpcPayloadTooLarge, hdr.PayloadSize)
	}
	return hdr, nil
}

// EncodeTaskConfigPayload frames one MSG_TASK_CONFIG payload: the fixed header
// (config length + target algorithm id) followed by the raw config JSON.
//
// The skeleton never parses the JSON: field semantics belong to each algorithm's
// config.schema.json. It only filters by algorithm id, because a FrameBroker
// broadcast reaches every package subscribed to that stream.
func EncodeTaskConfigPayload(algorithmID string, configJSON []byte) ([]byte, error) {
	if algorithmID == "" {
		return nil, errors.New("task config payload requires an algorithm id")
	}
	if len(algorithmID) >= taskConfigAlgorithmIDMaxBytes {
		return nil, fmt.Errorf(
			"algorithm id %q exceeds the %d-byte IPC field",
			algorithmID,
			taskConfigAlgorithmIDMaxBytes,
		)
	}
	if len(configJSON) > MaxIpcPayloadSize-TaskConfigHeaderSize {
		return nil, ErrIpcPayloadTooLarge
	}

	payload := make([]byte, TaskConfigHeaderSize+len(configJSON))
	binary.LittleEndian.PutUint32(payload[0:4], uint32(len(configJSON)))
	copy(payload[4:4+taskConfigAlgorithmIDMaxBytes], algorithmID)
	copy(payload[TaskConfigHeaderSize:], configJSON)
	return payload, nil
}
