package projection

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ScopeRequest generates dev/cal/eval conversation-ID files from the private split manifest
// (families[].split and families[].conversation_ids, as written by g3/scripts/split.py).
type ScopeRequest struct {
	SplitManifest, OutDir string
	Splits                []string       // splits to write; default dev, cal, eval
	Expect                map[string]int // optional expected conversation counts per split
}

type SplitReport struct {
	Split       string `json:"split"`
	Count       int    `json:"count"`
	ScopeSHA256 string `json:"scope_sha256"`
}

// ScopeReport carries only counts and hashes, never an ID.
type ScopeReport struct {
	Status              string        `json:"status"`
	SplitManifestSHA256 string        `json:"split_manifest_sha256"`
	Splits              []SplitReport `json:"splits"`
}

// GenerateScopes checks, over EVERY split in the manifest, that no ID repeats inside a split and
// that the splits are pairwise disjoint, before writing anything. Files are <split>.ids (sorted,
// LF, 0600) and are never overwritten.
func GenerateScopes(ctx context.Context, req ScopeRequest) (ScopeReport, error) {
	var rep ScopeReport
	splits := req.Splits
	if len(splits) == 0 {
		splits = []string{"dev", "cal", "eval"}
	}
	seenSplit := map[string]bool{}
	var want []string
	for _, s := range splits {
		if !validSplit(s) {
			return rep, refuse("split_invalid")
		}
		if !seenSplit[s] {
			seenSplit[s] = true
			want = append(want, s)
		}
	}
	for s := range req.Expect {
		if !validSplit(s) {
			return rep, refuse("split_invalid")
		}
	}
	if req.OutDir == "" {
		return rep, refuse("out_invalid")
	}
	b, err := readLimited(req.SplitManifest, "split_manifest_unreadable")
	if err != nil {
		return rep, err
	}
	bySplit, manifestSHA, err := SplitScopes(b)
	if err != nil {
		return rep, err
	}
	for _, s := range want {
		if len(bySplit[s]) == 0 {
			return rep, refuse("scope_empty")
		}
		if n, ok := req.Expect[s]; ok && n != len(bySplit[s]) {
			return rep, refuse("scope_count_mismatch")
		}
	}
	outDir, err := filepath.Abs(req.OutDir)
	if err != nil {
		return rep, refuse("out_invalid")
	}
	for _, s := range want {
		if _, err := os.Lstat(filepath.Join(outDir, s+".ids")); err == nil {
			return rep, refuse("out_exists")
		}
	}
	if err := os.MkdirAll(outDir, 0700); err != nil {
		return rep, refuse("out_invalid")
	}
	var made []string
	fail := func(code string) (ScopeReport, error) {
		for _, p := range made {
			os.Remove(p)
		}
		return ScopeReport{}, refuse(code)
	}
	rep.Status = "ok"
	rep.SplitManifestSHA256 = manifestSHA
	for _, s := range want {
		ids := bySplit[s]
		path := filepath.Join(outDir, s+".ids")
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return fail("out_exists")
			}
			return fail("out_invalid")
		}
		made = append(made, path)
		_, werr := f.WriteString(strings.Join(ids, "\n") + "\n")
		if cerr := f.Close(); werr != nil || cerr != nil {
			return fail("out_invalid")
		}
		rep.Splits = append(rep.Splits, SplitReport{Split: s, Count: len(ids), ScopeSHA256: ScopeSHA(ids)})
	}
	return rep, nil
}

// SplitScopes is the pure half of GenerateScopes: the conversation ids of every split of a split
// manifest (sorted), after the duplicate and disjointness checks, and the manifest sha256. It reads
// and writes nothing.
func SplitScopes(manifest []byte) (bySplit map[string][]string, manifestSHA256 string, err error) {
	var man struct {
		Families []struct {
			Split           string   `json:"split"`
			ConversationIDs []string `json:"conversation_ids"`
		} `json:"families"`
	}
	if json.Unmarshal(manifest, &man) != nil {
		return nil, "", refuse("split_manifest_invalid")
	}
	bySplit = map[string][]string{}
	for _, f := range man.Families {
		for _, id := range f.ConversationIDs {
			if !validID(id) {
				return nil, "", refuse("split_manifest_invalid")
			}
			bySplit[f.Split] = append(bySplit[f.Split], id)
		}
	}
	owner := map[string]string{}
	var names []string
	for s := range bySplit {
		names = append(names, s)
	}
	sort.Strings(names)
	for _, s := range names {
		ids := bySplit[s]
		sort.Strings(ids)
		for i := 1; i < len(ids); i++ {
			if ids[i] == ids[i-1] {
				return nil, "", refuse("scope_duplicate")
			}
		}
	}
	for _, s := range names {
		for _, id := range bySplit[s] {
			if o, ok := owner[id]; ok && o != s {
				return nil, "", refuse("scope_overlap")
			}
			owner[id] = s
		}
	}
	return bySplit, hex256(manifest), nil
}
