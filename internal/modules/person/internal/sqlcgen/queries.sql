-- name: CreatePersonIgnore :execrows
INSERT OR IGNORE INTO persons (
    id, person_id, name, primary_face_id, created_at, updated_at, source, source_name
) VALUES (
    ?, ?, ?, ?, ?, ?, ?, ?
);

-- name: CountPersonsByID :one
SELECT COUNT(*) FROM persons WHERE id = ?;

-- name: CountPersonsByExternalID :one
SELECT COUNT(*) FROM persons WHERE person_id = ?;

-- name: CountOtherPersonsByExternalID :one
SELECT COUNT(*) FROM persons WHERE person_id = ? AND id <> ?;

-- name: ListExistingPersonIDs :many
SELECT person_id FROM persons
WHERE person_id IS NOT NULL AND person_id IN (sqlc.slice('candidates'));

-- name: GetPersonByID :one
SELECT id, person_id, name, primary_face_id, created_at, updated_at, source, source_name
FROM persons
WHERE id = ?;

-- name: GetPersonByExternalID :one
SELECT id, person_id, name, primary_face_id, created_at, updated_at, source, source_name
FROM persons
WHERE person_id = ?;

-- name: ListPersonsForGallery :many
SELECT id, person_id, name, primary_face_id, created_at, updated_at, source, source_name
FROM persons
ORDER BY created_at ASC, id ASC
LIMIT ? OFFSET ?;

-- name: UpdatePersonName :execrows
UPDATE persons
SET name = ?, updated_at = ?
WHERE id = ?;

-- name: UpdatePersonNameAndBackfillExternalID :execrows
UPDATE persons
SET name = ?,
    updated_at = ?,
    person_id = CASE WHEN person_id IS NULL OR person_id = '' THEN ? ELSE person_id END
WHERE id = ?;

-- name: UpdatePersonPrimaryFace :exec
UPDATE persons
SET primary_face_id = ?, updated_at = ?
WHERE id = ?;

-- name: DeletePersonByID :execrows
DELETE FROM persons WHERE id = ?;

-- name: CreateFace :exec
INSERT INTO person_faces (
    id, person_id, image_path, feature_vector, created_at, storage_backend
) VALUES (
    ?, ?, ?, ?, ?, ?
);

-- name: GetFaceByID :one
SELECT id, person_id, image_path, feature_vector, created_at, storage_backend
FROM person_faces
WHERE id = ?;

-- name: ListFacesByPerson :many
SELECT id, person_id, image_path, feature_vector, created_at, storage_backend
FROM person_faces
WHERE person_id = ?
ORDER BY created_at ASC, id ASC;

-- name: ListFacesByPersonPaged :many
SELECT id, person_id, image_path, feature_vector, created_at, storage_backend
FROM person_faces
WHERE person_id = ?
ORDER BY created_at ASC, id ASC
LIMIT ? OFFSET ?;

-- name: ListFacesByPersonIDs :many
SELECT id, person_id, image_path, feature_vector, created_at, storage_backend
FROM person_faces
WHERE person_id IN (sqlc.slice('person_ids'))
ORDER BY created_at ASC, id ASC;

-- name: ListFaceSummariesByPersonID :many
SELECT id, person_id, image_path, created_at
FROM person_faces
WHERE person_id = ?
ORDER BY created_at ASC, id ASC;

-- name: ListFaceSummariesByPersonIDs :many
SELECT id, person_id, image_path, created_at
FROM person_faces
WHERE person_id IN (sqlc.slice('person_ids'))
ORDER BY created_at ASC, id ASC;

-- name: CountFacesByPerson :one
SELECT COUNT(*) FROM person_faces WHERE person_id = ?;

-- name: CountFaceByIDAndPerson :one
SELECT COUNT(*) FROM person_faces WHERE id = ? AND person_id = ?;

-- name: CountFacesGroupedByPersonIDs :many
SELECT person_id, CAST(COUNT(*) AS INTEGER) AS total
FROM person_faces
WHERE person_id IN (sqlc.slice('person_ids'))
GROUP BY person_id;

-- name: DeleteFacesByPerson :exec
DELETE FROM person_faces WHERE person_id = ?;

-- name: DeleteFaceByIDAndPerson :execrows
DELETE FROM person_faces WHERE id = ? AND person_id = ?;

-- name: GetEarliestFaceByPerson :one
SELECT id, person_id, image_path, feature_vector, created_at, storage_backend
FROM person_faces
WHERE person_id = ?
ORDER BY created_at ASC, id ASC
LIMIT 1;

-- name: ListSearchFaceItems :many
SELECT f.id AS face_id,
       f.person_id AS person_row_id,
       p.person_id AS person_external_id,
       p.name AS person_name,
       f.feature_vector AS feature_vector
FROM person_faces f
INNER JOIN persons p ON f.person_id = p.id;

-- name: ListSearchFaceItemsPaged :many
SELECT f.id AS face_id,
       f.person_id AS person_row_id,
       p.person_id AS person_external_id,
       p.name AS person_name,
       f.feature_vector AS feature_vector
FROM person_faces f
INNER JOIN persons p ON f.person_id = p.id
ORDER BY f.created_at ASC, f.id ASC
LIMIT ? OFFSET ?;

-- name: ListAllFacesForReextract :many
SELECT f.id AS face_id,
       f.person_id AS person_row_id,
       p.person_id AS person_external_id,
       p.name AS person_name,
       f.image_path AS image_path
FROM person_faces f
INNER JOIN persons p ON f.person_id = p.id
ORDER BY f.created_at ASC, f.id ASC;

-- name: ListFacesForReextractByPersonIDs :many
SELECT f.id AS face_id,
       f.person_id AS person_row_id,
       p.person_id AS person_external_id,
       p.name AS person_name,
       f.image_path AS image_path
FROM person_faces f
INNER JOIN persons p ON f.person_id = p.id
WHERE f.person_id IN (sqlc.slice('person_ids'))
ORDER BY f.created_at ASC, f.id ASC;

-- name: UpdateFaceFeature :execrows
UPDATE person_faces
SET feature_vector = ?
WHERE id = ?;

-- name: ListLocalFaces :many
SELECT id, image_path
FROM person_faces
WHERE storage_backend = 'local'
ORDER BY created_at ASC, id ASC;

-- name: MarkFaceMigrated :exec
UPDATE person_faces
SET storage_backend = ?
WHERE id = ? AND storage_backend = 'local';

-- name: ResolveGalleryFaces :many
SELECT f.id AS face_id,
       f.image_path,
       f.person_id AS person_row_id,
       p.person_id AS person_external_id,
       p.name AS person_name
FROM person_faces AS f
JOIN persons AS p ON p.id = f.person_id
WHERE f.id IN (sqlc.slice('face_ids'));
