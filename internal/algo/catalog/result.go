package algorithm

import (
	"github.com/nikonikowuw/Zhulong/internal/contracts/aitypes"
)

// ResultType corresponds to native zhulong_result_type_t in zhulong/plugin.h.
type ResultType = aitypes.ResultType

const (
	ResultTypeUnknown          = aitypes.ResultTypeUnknown
	ResultTypeDetection        = aitypes.ResultTypeDetection
	ResultTypeClassification   = aitypes.ResultTypeClassification
	ResultTypePersonStructure  = aitypes.ResultTypePersonStructure
	ResultTypeVehicleStructure = aitypes.ResultTypeVehicleStructure
	ResultTypeSceneStructure   = aitypes.ResultTypeSceneStructure
	ResultTypeCustom           = aitypes.ResultTypeCustom
)

// DetectionItem represents a single detected object with normalized coordinates.
type DetectionItem = aitypes.DetectionItem

// ClassificationItem represents a classification output.
type ClassificationItem = aitypes.ClassificationItem

// FaceCandidate represents one candidate match in Top-K face search.
type FaceCandidate = aitypes.FaceCandidate

// FaceSubItem represents a face sub-target mounted onto a person entity.
type FaceSubItem = aitypes.FaceSubItem

// PersonItem represents a detected person with body box and mounted face items (1:N).
type PersonItem = aitypes.PersonItem

// FaceStructureItem represents a face item in a flat scene structure.
type FaceStructureItem = aitypes.FaceStructureItem

// PlateSubItem represents a license plate mounted onto a vehicle entity.
type PlateSubItem = aitypes.PlateSubItem

// VehicleItem represents a detected vehicle with vehicle box and mounted plate items (1:N).
type VehicleItem = aitypes.VehicleItem

// InferenceResult is the unified inference output event payload.
type InferenceResult = aitypes.InferenceResult

// RawInferencePayload models the JSON payload serialized by an algorithm package process.
type RawInferencePayload = aitypes.RawInferencePayload

// Factory functions delegated to aitypes.
var (
	NewDetectionResult        = aitypes.NewDetectionResult
	NewClassificationResult   = aitypes.NewClassificationResult
	NewPersonStructureResult  = aitypes.NewPersonStructureResult
	NewVehicleStructureResult = aitypes.NewVehicleStructureResult
	NewSceneStructureResult   = aitypes.NewSceneStructureResult
	ParseInferenceResult      = aitypes.ParseInferenceResult
)
