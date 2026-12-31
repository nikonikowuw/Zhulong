package aitypes_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/contracts/aitypes"
)

func TestInferenceResultJSONEmptySlices(t *testing.T) {
	res := aitypes.NewDetectionResult(
		"cam_01",
		"safety_detector",
		1000,
		25,
	)
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	s := string(data)

	// Verify that empty arrays are rendered as [] and not null
	if !strings.Contains(s, `"detections":[]`) {
		t.Errorf("expected detections to be empty array [], got JSON: %s", s)
	}
	if !strings.Contains(s, `"classifications":[]`) {
		t.Errorf("expected classifications to be empty array [], got JSON: %s", s)
	}
	if !strings.Contains(s, `"persons":[]`) {
		t.Errorf("expected persons to be empty array [], got JSON: %s", s)
	}
	if !strings.Contains(s, `"vehicles":[]`) {
		t.Errorf("expected vehicles to be empty array [], got JSON: %s", s)
	}
}

func TestResultConstructorsInitializeEmptySlices(t *testing.T) {
	constructors := []struct {
		name      string
		taskType  string
		newResult func(string, string, int64, int64) aitypes.InferenceResult
	}{
		{
			name:      "detection",
			taskType:  aitypes.TaskTypeDetection,
			newResult: aitypes.NewDetectionResult,
		},
		{
			name:      "classification",
			taskType:  aitypes.TaskTypeClassification,
			newResult: aitypes.NewClassificationResult,
		},
		{
			name:      "person_structure",
			taskType:  aitypes.TaskTypePersonStructure,
			newResult: aitypes.NewPersonStructureResult,
		},
		{
			name:      "scene_structure",
			taskType:  aitypes.TaskTypeSceneStructure,
			newResult: aitypes.NewSceneStructureResult,
		},
		{
			name:      "vehicle_structure",
			taskType:  aitypes.TaskTypeVehicleStructure,
			newResult: aitypes.NewVehicleStructureResult,
		},
	}

	for _, constructor := range constructors {
		t.Run(constructor.name, func(t *testing.T) {
			res := constructor.newResult(
				"cam_01",
				"algo_01",
				123,
				7,
			)
			if res.TaskType != constructor.taskType {
				t.Fatalf("expected task type %q, got %q", constructor.taskType, res.TaskType)
			}
			hasNilSlice := res.Detections == nil ||
				res.Classifications == nil ||
				res.Persons == nil ||
				res.Faces == nil ||
				res.Vehicles == nil
			if hasNilSlice {
				t.Fatalf("expected all result slices to be initialized: %+v", res)
			}
		})
	}
}

func TestPersonStructureResultWithTopK(t *testing.T) {
	res := aitypes.NewPersonStructureResult(
		"cam_gate_01",
		"face_reid",
		1728800000123,
		42,
	)
	res.Persons = append(res.Persons, aitypes.PersonItem{
		TrackID:   101,
		BodyBox:   [4]float64{0.25, 0.12, 0.45, 0.85},
		BodyScore: 0.95,
		Faces: []aitypes.FaceSubItem{
			{
				Box:           [4]float64{0.31, 0.13, 0.39, 0.28},
				Quality:       0.92,
				Landmarks:     [][2]float64{{0.335, 0.18}, {0.365, 0.178}},
				Matched:       true,
				PersonID:      "emp_9527",
				PersonName:    "张三",
				MatchedFaceID: "face_img_01",
				Similarity:    0.94,
				IsFused:       true,
				Candidates: []aitypes.FaceCandidate{
					{
						PersonID:   "emp_9527",
						PersonName: "张三",
						FaceID:     "face_img_01",
						Similarity: 0.94,
					},
					{
						PersonID:   "emp_1002",
						PersonName: "李四",
						FaceID:     "face_img_02",
						Similarity: 0.82,
					},
				},
			},
		},
		Attributes: map[string]any{"gender": "male", "upper_color": "blue"},
	})

	data, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	var parsed aitypes.InferenceResult
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	if len(parsed.Persons) != 1 {
		t.Fatalf("expected 1 person, got %d", len(parsed.Persons))
	}
	p := parsed.Persons[0]
	if len(p.Faces) != 1 {
		t.Fatalf("expected 1 face, got %d", len(p.Faces))
	}
	face := p.Faces[0]
	isTop1Match := face.PersonID == "emp_9527" &&
		face.PersonName == "张三" &&
		face.MatchedFaceID == "face_img_01"
	if !isTop1Match {
		t.Errorf("unexpected top-1 match: %+v", face)
	}
	if len(face.Candidates) != 2 {
		t.Fatalf("expected 2 candidates in top-k, got %d", len(face.Candidates))
	}
	hasValidCandidateIDs := face.Candidates[0].FaceID == "face_img_01" &&
		face.Candidates[1].FaceID == "face_img_02"
	if !hasValidCandidateIDs {
		t.Errorf("unexpected candidates face_id list: %+v", face.Candidates)
	}
	if p.Attributes["gender"] != "male" {
		t.Errorf("unexpected attributes: %+v", p.Attributes)
	}
}

func TestParseInferenceResult(t *testing.T) {
	// 1. Detection
	detJSON := []byte(`{
		"stream_id": 1,
		"pts": 1000,
		"cost_ms": 12,
		"task_type": "detection",
		"detections": [
			{"box": [0.1, 0.2, 0.3, 0.4], "label": "person", "score": 0.95}
		],
		"classifications": [],
		"persons": []
	}`)
	detRes, err := aitypes.ParseInferenceResult("cam_1", "algo_det", detJSON)
	if err != nil {
		t.Fatalf("ParseInferenceResult detection failed: %v", err)
	}
	if detRes.TaskType != aitypes.TaskTypeDetection || len(detRes.Detections) != 1 {
		t.Fatalf("unexpected detection result: %+v", detRes)
	}
	if detRes.Detections[0].Label != "person" || detRes.Detections[0].Score != 0.95 {
		t.Errorf("unexpected detection item: %+v", detRes.Detections[0])
	}

	// 2. Classification
	clsJSON := []byte(`{
		"stream_id": 1,
		"pts": 2000,
		"cost_ms": 8,
		"task_type": "classification",
		"detections": [],
		"classifications": [
			{"label": "cat", "score": 0.88}
		],
		"persons": []
	}`)
	clsRes, err := aitypes.ParseInferenceResult("cam_1", "algo_cls", clsJSON)
	if err != nil {
		t.Fatalf("ParseInferenceResult classification failed: %v", err)
	}
	if clsRes.TaskType != aitypes.TaskTypeClassification || len(clsRes.Classifications) != 1 {
		t.Fatalf("unexpected classification result: %+v", clsRes)
	}

	// 3. Person structure with capture_time_ms, matched_face_id and candidates face_id
	// 入口单向归一化：TaskTypePersonStructure 转换为 TaskTypeSceneStructure，faces 提取至顶层，回填 PersonIndex
	captureMs := int64(1729000000123)
	psJSON := []byte(`{
		"stream_id": 1,
		"pts": 3000,
		"capture_time_ms": 1729000000123,
		"cost_ms": 25,
		"task_type": "person_structure",
		"detections": [],
		"classifications": [],
		"persons": [
			{
				"track_id": 10,
				"body_box": [0.1, 0.1, 0.5, 0.8],
				"body_score": 0.9,
				"faces": [
					{
						"box": [0.2, 0.2, 0.3, 0.3],
						"quality": 0.95,
						"landmarks": [[0.22, 0.25], [0.28, 0.25], [0.25, 0.27], [0.23, 0.29], [0.27, 0.29]],
						"matched": true,
						"similarity": 0.91,
						"person_id": "user_1",
						"person_name": "Bob",
						"matched_face_id": "face_bob_01",
						"candidates": [
							{"person_id": "user_1", "person_name": "Bob", "face_id": "face_bob_01", "similarity": 0.91}
						]
					}
				]
			}
		]
	}`)
	psRes, err := aitypes.ParseInferenceResult("cam_1", "algo_face", psJSON)
	if err != nil {
		t.Fatalf("ParseInferenceResult person structure failed: %v", err)
	}
	hasValidSceneStructure := psRes.TaskType == aitypes.TaskTypeSceneStructure &&
		len(psRes.Persons) == 1 &&
		len(psRes.Faces) == 1
	if !hasValidSceneStructure {
		t.Fatalf("unexpected person structure normalized result: %+v", psRes)
	}
	if psRes.Timestamp.UnixMilli() != captureMs {
		t.Errorf(
			"expected Timestamp UnixMilli to match capture_time_ms %d, got %d",
			captureMs,
			psRes.Timestamp.UnixMilli(),
		)
	}
	if psRes.Persons[0].TrackID != 10 || len(psRes.Persons[0].Faces) != 0 {
		t.Errorf("expected clean person without nested faces: %+v", psRes.Persons[0])
	}
	if psRes.Faces[0].PersonIndex != 0 || psRes.Faces[0].PersonID != "user_1" {
		t.Errorf("unexpected normalized face content: %+v", psRes.Faces[0])
	}
	if psRes.Faces[0].MatchedFaceID != "face_bob_01" {
		t.Errorf("expected matched_face_id 'face_bob_01', got %s", psRes.Faces[0].MatchedFaceID)
	}
	if len(psRes.Faces[0].Candidates) != 1 || psRes.Faces[0].Candidates[0].FaceID != "face_bob_01" {
		t.Errorf("unexpected candidates in parsed result: %+v", psRes.Faces[0].Candidates)
	}

	// 3b. Person structure 退化伪人体物理剔除测试
	degenJSON := []byte(`{
		"stream_id": 1,
		"pts": 3050,
		"task_type": "person_structure",
		"persons": [
			{
				"track_id": 0,
				"body_box": [0.2, 0.2, 0.3, 0.3],
				"body_score": 0.92,
				"faces": [
					{"box": [0.2, 0.2, 0.3, 0.3], "quality": 0.92, "matched": false}
				]
			}
		]
	}`)
	degenRes, err := aitypes.ParseInferenceResult("cam_1", "algo_face", degenJSON)
	if err != nil {
		t.Fatalf("ParseInferenceResult degen failed: %v", err)
	}
	if len(degenRes.Persons) != 0 {
		t.Errorf("expected degen pseudo-person to be physically eliminated, got %d persons", len(degenRes.Persons))
	}
	isIsolatedFace := len(degenRes.Faces) == 1 && degenRes.Faces[0].PersonIndex == -1
	if !isIsolatedFace {
		t.Errorf("expected isolated face with PersonIndex=-1, got: %+v", degenRes.Faces)
	}

	// 3c. Scene structure (Type 5) 原生平级解析
	sceneJSON := []byte(`{
		"stream_id": 1,
		"pts": 3100,
		"task_type": "scene_structure",
		"persons": [
			{"track_id": 101, "body_box": [0.1, 0.2, 0.5, 0.9], "body_score": 0.88}
		],
		"faces": [
			{"box": [0.2, 0.25, 0.35, 0.45], "quality": 0.96, "person_index": 0, "matched": true, "person_name": "Alice"}
		]
	}`)
	sceneRes, err := aitypes.ParseInferenceResult("cam_1", "algo_face", sceneJSON)
	if err != nil {
		t.Fatalf("ParseInferenceResult scene structure failed: %v", err)
	}
	hasValidSceneCounts := sceneRes.TaskType == aitypes.TaskTypeSceneStructure &&
		len(sceneRes.Persons) == 1 &&
		len(sceneRes.Faces) == 1
	if !hasValidSceneCounts {
		t.Fatalf("unexpected scene structure result: %+v", sceneRes)
	}
	hasValidSceneFields := sceneRes.Persons[0].TrackID == 101 &&
		sceneRes.Faces[0].PersonName == "Alice" &&
		sceneRes.Faces[0].PersonIndex == 0
	if !hasValidSceneFields {
		t.Errorf("unexpected scene fields: %+v", sceneRes)
	}

	// 4. Algorithm ID resolution from payload or fallback
	withAlgoIDJSON := []byte(`{
		"stream_id": 1,
		"pts": 1000,
		"task_type": "detection",
		"algorithm_id": "algo_from_payload",
		"detections": []
	}`)
	resWithAlgo, err := aitypes.ParseInferenceResult("cam_1", "fallback_algo", withAlgoIDJSON)
	if err != nil {
		t.Fatalf("ParseInferenceResult failed: %v", err)
	}
	if resWithAlgo.AlgorithmID != "algo_from_payload" {
		t.Errorf("expected algorithm_id 'algo_from_payload', got %q", resWithAlgo.AlgorithmID)
	}

	withoutAlgoIDJSON := []byte(`{
		"stream_id": 1,
		"pts": 1000,
		"task_type": "detection",
		"detections": []
	}`)
	resWithoutAlgo, err := aitypes.ParseInferenceResult("cam_1", "fallback_algo", withoutAlgoIDJSON)
	if err != nil {
		t.Fatalf("ParseInferenceResult failed: %v", err)
	}
	if resWithoutAlgo.AlgorithmID != "fallback_algo" {
		t.Errorf("expected algorithm_id 'fallback_algo', got %q", resWithoutAlgo.AlgorithmID)
	}

	// 5. Vehicle structure
	vehJSON := []byte(`{
		"stream_id": 1,
		"pts": 4000,
		"cost_ms": 18,
		"task_type": "vehicle_structure",
		"detections": [],
		"classifications": [],
		"persons": [],
		"vehicles": [
			{
				"track_id": 42,
				"vehicle_box": [0.1, 0.2, 0.6, 0.7],
				"vehicle_score": 0.93,
				"vehicle_type": "suv",
				"vehicle_color": "black",
				"plates": [
					{
						"box": [0.25, 0.55, 0.45, 0.65],
						"score": 0.97,
						"plate_number": "粤B88888",
						"plate_color": "蓝色",
						"plate_type": 0
					}
				]
			}
		]
	}`)
	vehRes, err := aitypes.ParseInferenceResult("cam_1", "algo_plate", vehJSON)
	if err != nil {
		t.Fatalf("ParseInferenceResult vehicle structure failed: %v", err)
	}
	if vehRes.TaskType != aitypes.TaskTypeVehicleStructure || len(vehRes.Vehicles) != 1 {
		t.Fatalf("unexpected vehicle structure result: %+v", vehRes)
	}
	v := vehRes.Vehicles[0]
	hasValidVehicle := v.TrackID == 42 &&
		v.VehicleType == "suv" &&
		v.VehicleColor == "black"
	if !hasValidVehicle {
		t.Errorf("unexpected vehicle fields: %+v", v)
	}
	hasValidPlates := len(v.Plates) == 1 &&
		v.Plates[0].PlateNumber == "粤B88888" &&
		v.Plates[0].PlateColor == "蓝色"
	if !hasValidPlates {
		t.Errorf("unexpected plates content: %+v", v.Plates)
	}

	// 6. Invalid or empty
	if _, err := aitypes.ParseInferenceResult("cam_1", "algo", nil); err == nil {
		t.Errorf("expected error for nil payload")
	}
	if _, err := aitypes.ParseInferenceResult("cam_1", "algo", []byte(`{invalid}`)); err == nil {
		t.Errorf("expected error for invalid json")
	}

	// 7. PTSUS fidelity (pts_us = 0 preserved, positive preserved, missing omitted) & non-null nested slices
	ptsCases := []struct {
		name      string
		raw       string
		wantNil   bool
		wantPTSUS int64
	}{
		{
			name: "first_frame_zero_pts_us",
			raw: `{
				"stream_id": 1,
				"pts": 1000,
				"pts_us": 0,
				"task_type": "scene_structure",
				"persons": [
					{"track_id": 7, "body_box": [0.1, 0.2, 0.4, 0.8], "body_score": 0.9}
				],
				"faces": [
					{"box": [0.15, 0.22, 0.25, 0.35], "quality": 0.92, "person_index": 0, "matched": false}
				]
			}`,
			wantNil:   false,
			wantPTSUS: 0,
		},
		{
			name: "positive_pts_us",
			raw: `{
				"stream_id": 1,
				"pts": 4600,
				"pts_us": 40000,
				"task_type": "detection",
				"detections": []
			}`,
			wantNil:   false,
			wantPTSUS: 40000,
		},
		{
			name: "omitted_pts_us",
			raw: `{
				"stream_id": 1,
				"pts": 4600,
				"task_type": "detection",
				"detections": []
			}`,
			wantNil:   true,
			wantPTSUS: 0,
		},
	}

	for _, tc := range ptsCases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := aitypes.ParseInferenceResult("cam_1", "algo_test", []byte(tc.raw))
			if err != nil {
				t.Fatalf("ParseInferenceResult failed: %v", err)
			}
			marshaled, err := json.Marshal(parsed)
			if err != nil {
				t.Fatalf("json.Marshal failed: %v", err)
			}
			js := string(marshaled)
			if tc.wantNil {
				if parsed.PTSUS != nil {
					t.Fatalf("expected nil PTSUS, got %v", *parsed.PTSUS)
				}
				if strings.Contains(js, `"pts_us"`) {
					t.Fatalf("expected omitted pts_us in JSON, got %s", js)
				}
			} else {
				if parsed.PTSUS == nil || *parsed.PTSUS != tc.wantPTSUS {
					t.Fatalf("expected PTSUS=%d, got %v", tc.wantPTSUS, parsed.PTSUS)
				}
				if !strings.Contains(js, `"pts_us":`) {
					t.Fatalf("expected pts_us in JSON, got %s", js)
				}
			}
			if strings.Contains(js, `"faces":null`) || strings.Contains(js, `"landmarks":null`) {
				t.Fatalf("expected non-null faces/landmarks arrays in JSON, got %s", js)
			}
		})
	}
}

func TestFaceFeatureVectorDecodeAndBroadcastIsolation(t *testing.T) {
	// Construct 512 float32 bytes little-endian
	feats := make([]float32, aitypes.FaceFeatureDimension)
	feats[0] = 1.0
	feats[1] = -0.5
	featBytes := make([]byte, aitypes.FaceFeatureByteLen)
	for i, f := range feats {
		binary.LittleEndian.PutUint32(featBytes[i*4:(i+1)*4], math.Float32bits(f))
	}
	validB64 := base64.StdEncoding.EncodeToString(featBytes)

	// Construct NaN float32 bytes
	nanBytes := make([]byte, aitypes.FaceFeatureByteLen)
	copy(nanBytes, featBytes)
	binary.LittleEndian.PutUint32(nanBytes[0:4], math.Float32bits(float32(math.NaN())))
	nanB64 := base64.StdEncoding.EncodeToString(nanBytes)

	// Construct zero float32 bytes
	zeroBytes := make([]byte, aitypes.FaceFeatureByteLen)
	zeroB64 := base64.StdEncoding.EncodeToString(zeroBytes)

	t.Run("scene_structure_valid_feature", func(t *testing.T) {
		raw := fmt.Sprintf(`{
			"stream_id": 1,
			"pts": 100,
			"task_type": "scene_structure",
			"faces": [
				{
					"box": [0.1, 0.2, 0.3, 0.4],
					"quality": 0.95,
					"matched": false,
					"feature_b64": %q
				}
			]
		}`, validB64)
		res, err := aitypes.ParseInferenceResult("cam_1", "face_algo", []byte(raw))
		if err != nil {
			t.Fatalf("ParseInferenceResult failed: %v", err)
		}
		if len(res.Faces) != 1 {
			t.Fatalf("expected 1 face, got %d", len(res.Faces))
		}
		face := res.Faces[0]
		if len(face.FeatureVector) != aitypes.FaceFeatureByteLen {
			t.Fatalf("expected FeatureVector len %d, got %d", aitypes.FaceFeatureByteLen, len(face.FeatureVector))
		}
		if !bytes.Equal(face.FeatureVector, featBytes) {
			t.Fatalf("FeatureVector bytes mismatch")
		}

		// Verify broadcast isolation: json.Marshal MUST NOT contain feature_vector or feature_b64
		marshaled, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		js := string(marshaled)
		if strings.Contains(js, "feature_vector") || strings.Contains(js, "feature_b64") {
			t.Fatalf("broadcast leakage detected in marshaled json: %s", js)
		}
	})

	t.Run("scene_structure_invalid_features_fallback_to_nil", func(t *testing.T) {
		invalidCases := []struct {
			name string
			b64  string
		}{
			{
				name: "nan",
				b64:  nanB64,
			},
			{
				name: "zero_norm",
				b64:  zeroB64,
			},
			{
				name: "corrupted_base64",
				b64:  "not-a-valid-base64!!!",
			},
			{
				name: "too_short",
				b64:  base64.StdEncoding.EncodeToString([]byte{1, 2, 3}),
			},
		}

		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				raw := fmt.Sprintf(`{
					"stream_id": 1,
					"pts": 100,
					"task_type": "scene_structure",
					"faces": [
						{
							"box": [0.1, 0.2, 0.3, 0.4],
							"quality": 0.95,
							"matched": false,
							"feature_b64": %q
						}
					]
				}`, tc.b64)
				res, err := aitypes.ParseInferenceResult("cam_1", "face_algo", []byte(raw))
				if err != nil {
					t.Fatalf("ParseInferenceResult should succeed even with invalid feature, got: %v", err)
				}
				if len(res.Faces) != 1 {
					t.Fatalf("expected 1 face, got %d", len(res.Faces))
				}
				if res.Faces[0].FeatureVector != nil {
					t.Fatalf("expected nil FeatureVector for %s, got len %d", tc.name, len(res.Faces[0].FeatureVector))
				}
			})
		}
	})

	t.Run("person_structure_fallback_copies_feature_vector", func(t *testing.T) {
		raw := fmt.Sprintf(`{
			"stream_id": 1,
			"pts": 100,
			"task_type": "person_structure",
			"persons": [
				{
					"track_id": 10,
					"body_box": [0.1, 0.1, 0.8, 0.8],
					"body_score": 0.9,
					"faces": [
						{
							"box": [0.2, 0.2, 0.4, 0.4],
							"quality": 0.88,
							"matched": true,
							"person_id": "p1",
							"feature_b64": %q
						}
					]
				}
			]
		}`, validB64)
		res, err := aitypes.ParseInferenceResult("cam_1", "face_algo", []byte(raw))
		if err != nil {
			t.Fatalf("ParseInferenceResult failed: %v", err)
		}
		if len(res.Faces) != 1 {
			t.Fatalf("expected 1 face, got %d", len(res.Faces))
		}
		if !bytes.Equal(res.Faces[0].FeatureVector, featBytes) {
			t.Fatalf("FeatureVector was not copied in person_structure fallback")
		}
	})
}

// TestParsePersonStructureKeepsFaceAttributes 钉住旧出口 (type 3) 的人脸属性解析。
//
// PERSON_STRUCTURE 会把人脸从 PersonItem.Faces 搬到顶层 Faces（或退化成孤立脸），
// 这意味着属性字段必须被**显式**带过去 —— 构造 FaceStructureItem 的每一个字面量
// 都可能悄悄漏掉它。这里用真实载荷跑一次 ParseInferenceResult 兜底。
func TestParsePersonStructureKeepsFaceAttributes(t *testing.T) {
	payload := `{
		"pts": 1000,
		"capture_time_ms": 1731000000000,
		"cost_ms": 42,
		"task_type": "person_structure",
		"persons": [
			{
				"body_box": [0.1, 0.1, 0.5, 0.9],
				"body_score": 0.9,
				"attributes": {"ShortSleeve": 0.88},
				"faces": [
					{
						"box": [0.2, 0.15, 0.34, 0.30],
						"quality": 0.9,
						"attributes": {"Female": 0.93, "Age18-30": 1.0}
					}
				]
			},
			{
				"body_box": [0.6, 0.2, 0.9, 0.6],
				"body_score": 0.85,
				"faces": [
					{
						"box": [0.6, 0.2, 0.9, 0.6],
						"quality": 0.85,
						"attributes": {"Male": 0.97}
					}
				]
			}
		]
	}`

	res, err := aitypes.ParseInferenceResult("cam_01", "algo_01", []byte(payload))
	if err != nil {
		t.Fatalf("ParseInferenceResult failed: %v", err)
	}

	if len(res.Faces) != 2 {
		t.Fatalf("expected 2 faces (1 attached + 1 closeup), got %d", len(res.Faces))
	}

	// 关联人脸：人体通道与人脸通道各管各的。
	attached := res.Faces[0]
	if attached.PersonIndex != 0 {
		t.Errorf("expected the first face attached to person 0, got index %d", attached.PersonIndex)
	}
	if attached.Attributes["Female"] != 0.93 {
		t.Errorf("attached face must keep its own attributes, got %+v", attached.Attributes)
	}
	if _, ok := attached.Attributes["ShortSleeve"]; ok {
		t.Errorf("person attributes must not leak onto the face, got %+v", attached.Attributes)
	}

	// 近景退化项：伪人体被剔除，人脸变成孤立脸，属性照样跟着走。
	closeup := res.Faces[1]
	if closeup.PersonIndex != -1 {
		t.Errorf("expected the closeup face to be isolated, got index %d", closeup.PersonIndex)
	}
	if closeup.Attributes["Male"] != 0.97 {
		t.Errorf("closeup face must keep its own attributes, got %+v", closeup.Attributes)
	}
}
