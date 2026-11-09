package projection

import (
	"context"
	"errors"

	"aluna/minerva/model"
	"aluna/minerva/storage"
)

var errNotImplemented = errors.New("not implemented")

const (
	ManifestSchema       = "g3-projection-manifest/1"
	ProjectionVersion    = "source-projection/1"
	StoreManifestVersion = "g3-store-manifest/1"
)

// projectFault is a test seam: a non-nil error from it aborts Project at the named stage.
var projectFault func(stage string) error

type Request struct {
	SnapshotPath, ExpectSnapshotSHA, ScopeFile, OutDir, ManifestOut string
	Split, Zone, Namespace                                          string
}

type Counts struct {
	Conversations  int   `json:"conversations"`
	Events         int   `json:"events"`
	Occurrences    int   `json:"occurrences"`
	Artifacts      int   `json:"artifacts"`
	Parts          int   `json:"parts"`
	VisibleParts   int   `json:"visible_parts"`
	VisibleBytes   int64 `json:"visible_bytes"`
	OffPathSkipped int   `json:"off_path_skipped"`
}

type ConversationEntry struct {
	ID         string `json:"id"`
	PathEvents int    `json:"path_events"`
	PathSHA256 string `json:"path_sha256"`
}

type Manifest struct {
	Schema              string              `json:"schema"`
	ProjectionVersion   string              `json:"projection_version"`
	Split               string              `json:"split"`
	SnapshotSHA256      string              `json:"snapshot_sha256"`
	ScopeSHA256         string              `json:"scope_sha256"`
	ScopeCount          int                 `json:"scope_count"`
	TimeBindingSHA256   string              `json:"time_binding_sha256"`
	Zone                string              `json:"zone"`
	SourceNamespace     string              `json:"source_namespace"`
	SpaceID             string              `json:"space_id"`
	Provider            string              `json:"provider"`
	Origin              string              `json:"origin"`
	Counts              Counts              `json:"counts"`
	PerConversation     []ConversationEntry `json:"per_conversation"`
	StoreManifestSHA256 string              `json:"store_manifest_sha256"`
}

func (m Manifest) CanonicalJSON() ([]byte, error) { return nil, errNotImplemented }

func ReadManifest(path string) (Manifest, error) { return Manifest{}, errNotImplemented }

type Scope struct {
	IDs    []string
	SHA256 string
}

func ReadScope(path string) (Scope, error) { return Scope{}, errNotImplemented }

// ScopeSHA hashes the canonical scope bytes: sorted unique IDs, each followed by LF.
func ScopeSHA(ids []string) string { return "" }

// BindingFor is the corpus time binding of a projected store.
func BindingFor(provider, origin, zone string) model.TimeBinding { return model.TimeBinding{} }

// Namespace is g3/<split>/<snap12>/<scope12>/<bind12>.
func Namespace(split, snapSHA, scopeSHA, bindingSHA string) string { return "" }

type Reader struct{}

func OpenSnapshot(ctx context.Context, path, expectSHA string) (*Reader, error) {
	return nil, errNotImplemented
}
func (r *Reader) Recheck() error { return errNotImplemented }
func (r *Reader) Close() error   { return errNotImplemented }

func Project(ctx context.Context, r Request) (Manifest, error) { return Manifest{}, errNotImplemented }

func StoreManifestSHA(ctx context.Context, storeDir string) (string, error) {
	return "", errNotImplemented
}

type VerifyRequest struct {
	StoreDir, ManifestPath, SnapshotPath, ExpectSnapshotSHA, ScopeFile string
}

type VerifyReport struct {
	Status              string `json:"status"`
	StoreManifestSHA256 string `json:"store_manifest_sha256"`
	Conversations       int    `json:"conversations"`
	Events              int    `json:"events"`
}

func Verify(ctx context.Context, r VerifyRequest) (VerifyReport, error) {
	return VerifyReport{}, errNotImplemented
}

type ScopeRequest struct {
	SplitManifest, OutDir string
	Splits                []string
	Expect                map[string]int
}

type SplitReport struct {
	Split       string `json:"split"`
	Count       int    `json:"count"`
	ScopeSHA256 string `json:"scope_sha256"`
}

type ScopeReport struct {
	Status              string        `json:"status"`
	SplitManifestSHA256 string        `json:"split_manifest_sha256"`
	Splits              []SplitReport `json:"splits"`
}

func GenerateScopes(ctx context.Context, r ScopeRequest) (ScopeReport, error) {
	return ScopeReport{}, errNotImplemented
}

// PathRow is one current-revision event: the decoded event and the verbatim stored columns.
type PathRow struct {
	Event model.Event
	Row   storage.ProjectionEvent
}

// WalkPath assembles root -> leaf of one conversation; any gap is path_incomplete.
func WalkPath(leaf, conversationID string, load func(id string) (PathRow, bool, error)) ([]PathRow, error) {
	return nil, errNotImplemented
}
