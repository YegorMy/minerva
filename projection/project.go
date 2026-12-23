package projection

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// projectFault is a test seam: a non-nil error from it aborts Project at the named stage.
var projectFault func(stage string) error

func fault(stage string) error {
	if projectFault != nil {
		return projectFault(stage)
	}
	return nil
}

// Request names every path the tool touches: the snapshot (read-only), the scope file, the new
// store directory and an optional new manifest file. There is no other input.
type Request struct {
	SnapshotPath, ExpectSnapshotSHA, ScopeFile, OutDir, ManifestOut string
	Split, Zone, Namespace                                          string
}

func zoneOK(z string) bool {
	if z == "" || z == "Local" {
		return false
	}
	_, err := time.LoadLocation(z)
	return err == nil
}

// Project writes a source-only baseline store for one split into the NEW directory OutDir.
// On any failure it removes exactly what this call created (and nothing else).
func Project(ctx context.Context, req Request) (m Manifest, err error) {
	if !validSplit(req.Split) {
		return m, refuse("split_invalid")
	}
	if !zoneOK(req.Zone) {
		return m, refuse("zone_invalid")
	}
	if req.OutDir == "" {
		return m, refuse("out_invalid")
	}
	outDir, e := filepath.Abs(req.OutDir)
	if e != nil {
		return m, refuse("out_invalid")
	}
	manifestOut := ""
	if req.ManifestOut != "" {
		if manifestOut, e = filepath.Abs(req.ManifestOut); e != nil {
			return m, refuse("out_invalid")
		}
	}
	if _, e := os.Lstat(outDir); e == nil {
		return m, refuse("out_exists")
	}
	if manifestOut != "" {
		if _, e := os.Lstat(manifestOut); e == nil {
			return m, refuse("out_exists")
		}
	}
	scope, err := ReadScope(req.ScopeFile)
	if err != nil {
		return m, err
	}
	rd, err := OpenSnapshot(ctx, req.SnapshotPath, req.ExpectSnapshotSHA)
	if err != nil {
		return m, err
	}
	defer rd.Close()
	c, err := collect(ctx, rd, scope.IDs)
	if err != nil {
		return m, err
	}
	if err := rd.Recheck(); err != nil {
		return m, err
	}
	if err := rd.Close(); err != nil {
		return m, err
	}
	binding := BindingFor(c.Provider, c.Origin, req.Zone)
	if err := binding.Validate(); err != nil {
		return m, refuse("zone_invalid")
	}
	ns := Namespace(req.Split, rd.SHA256(), scope.SHA256, binding.SHA256())
	if req.Namespace != "" && req.Namespace != ns {
		return m, refuse("namespace_mismatch")
	}

	if err := fault("before_claim"); err != nil {
		return m, err
	}
	var madeManifest, madeOut bool
	defer func() {
		if err == nil {
			return
		}
		if madeOut {
			os.RemoveAll(outDir)
		}
		if madeManifest {
			os.Remove(manifestOut)
		}
	}()
	if manifestOut != "" {
		f, e := os.OpenFile(manifestOut, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			if errors.Is(e, os.ErrExist) {
				return m, refuse("out_exists")
			}
			return m, refuse("out_invalid")
		}
		madeManifest = true
		f.Close()
	}
	if e := os.Mkdir(outDir, 0700); e != nil {
		if errors.Is(e, os.ErrExist) {
			return m, refuse("out_exists")
		}
		return m, refuse("out_invalid")
	}
	madeOut = true
	if err := fault("after_claim"); err != nil {
		return m, err
	}

	st, err := sqlite.Open(ctx, outDir, nil)
	if err != nil {
		return m, err
	}
	auth := model.Auth{Principal: "g3-projection", Owner: true, Spaces: []string{c.Space}, Writable: true}
	err = st.ImportProjection(ctx, auth, storage.Projection{SpaceID: c.Space, Conversations: c.Conversations, Artifacts: c.Artifacts, Events: c.Events, Binding: binding})
	if cerr := st.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return m, err
	}
	if err := fault("after_import"); err != nil {
		return m, err
	}
	storeSHA, err := StoreManifestSHA(ctx, outDir)
	if err != nil {
		return m, err
	}
	m = Manifest{
		Schema: ManifestSchema, ProjectionVersion: ProjectionVersion, VisibleBytesDef: VisibleBytesDefinition, EngineVisibleDef: model.VisiblePartsVersion, Split: req.Split,
		SnapshotSHA256: rd.SHA256(), ScopeSHA256: scope.SHA256, ScopeCount: len(scope.IDs),
		TimeBindingSHA256: binding.SHA256(), Zone: req.Zone, SourceNamespace: ns,
		SpaceID: c.Space, Provider: c.Provider, Origin: c.Origin,
		Counts: c.Counts, PerConversation: c.Entries, StoreManifestSHA256: storeSHA,
	}
	if err := fault("before_manifest"); err != nil {
		return Manifest{}, err
	}
	if manifestOut != "" {
		b, err := m.CanonicalJSON()
		if err != nil {
			return Manifest{}, err
		}
		if err := os.WriteFile(manifestOut, b, 0600); err != nil {
			return Manifest{}, err
		}
	}
	return m, nil
}
