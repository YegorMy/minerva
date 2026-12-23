package evaluation

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
)

// publishJSON exposes only a complete, fsynced file. Link preserves exclusive
// creation; a crash before publication can leave an unused private temporary file.
func publishJSON(path string, b []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".json-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Link(tmp, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func readRow(dir string, out *Row) error {
	var recovered Row
	if err := readJSON(dir, "RECOVERED.json", &recovered); err == nil {
		var original Row
		if e := readJSON(dir, "RESULT.json", &original); !errors.Is(e, errJSONInvalid) || recovered.Status != "error" || recovered.ErrorClass != "retrieval_interrupted" {
			return invalid()
		}
		*out = recovered
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return readJSON(dir, "RESULT.json", out)
}

// Receipt is an integrity manifest for completed retrieval outputs, not a
// signature against an actor able to replace all files. It is published once and
// its digest can be retained outside the run directory with the evaluation report.
type Receipt struct {
	Schema       string            `json:"schema"`
	FreezeSHA256 string            `json:"freeze_sha256"`
	PlanSHA256   string            `json:"plan_sha256"`
	Indexes      map[string]string `json:"indexes"`
}

func receiptForPlan(dir string, p *Plan, raw []byte) (Receipt, error) {
	r := Receipt{Schema: "e1-retrieval-receipt/1", FreezeSHA256: p.FreezeSHA256, PlanSHA256: artifact.SHA256Hex(raw), Indexes: map[string]string{}}
	for _, row := range p.Rows {
		if row.Status != "ready" {
			continue
		}
		if !artifact.IsSHA256(row.IndexKey) {
			return r, invalid()
		}
		if _, ok := r.Indexes[row.IndexKey]; ok {
			continue
		}
		b, err := artifact.ReadInside(dir, filepath.Join("indexes", row.IndexKey, "RESULT.json"), maxResultBytes)
		if err != nil {
			return r, err
		}
		r.Indexes[row.IndexKey] = artifact.SHA256Hex(b)
	}
	return r, nil
}
func expectedReceipt(dir string, p *Plan) (Receipt, error) {
	b, err := artifact.ReadInside(dir, "RETRIEVAL-PLAN.json", maxResultBytes)
	if err != nil {
		return Receipt{}, err
	}
	var diskPlan Plan
	if err = artifact.DecodeStrict(b, &diskPlan); err != nil {
		return Receipt{}, err
	}
	if !sameJSON(diskPlan, p) {
		return Receipt{}, invalid()
	}
	return receiptForPlan(dir, p, b)
}

// Publish the receipt before the plan. Once a plan exists a missing receipt is
// corruption, never an invitation to re-seal mutable output files.
func sealPlan(dir string, p *Plan) error {
	var oldPlan Plan
	if err := readJSON(dir, "RETRIEVAL-PLAN.json", &oldPlan); err == nil {
		if !sameJSON(oldPlan, p) {
			return invalid()
		}
		return verifyReceipt(dir, p, "")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := artifact.Marshal(p)
	if err != nil {
		return err
	}
	r, err := receiptForPlan(dir, p, raw)
	if err != nil {
		return err
	}
	var old Receipt
	if err = readJSON(dir, "RETRIEVAL-RECEIPT.json", &old); errors.Is(err, os.ErrNotExist) {
		if err = writeJSON(filepath.Join(dir, "RETRIEVAL-RECEIPT.json"), r); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !sameJSON(old, r) {
		return invalid()
	}
	return writeJSON(filepath.Join(dir, "RETRIEVAL-PLAN.json"), p)
}

func verifyReceipt(dir string, p *Plan, expectedSHA256 string) error {
	r, err := expectedReceipt(dir, p)
	if err != nil {
		return err
	}
	var stored Receipt
	raw, err := artifact.ReadInside(dir, "RETRIEVAL-RECEIPT.json", 4<<20)
	if err != nil {
		return err
	}
	if expectedSHA256 != "" && artifact.SHA256Hex(raw) != expectedSHA256 {
		return invalid()
	}
	if err = artifact.DecodeStrict(raw, &stored); err != nil {
		return err
	}
	if !sameJSON(stored, r) {
		return invalid()
	}
	return nil
}

func ReceiptSHA256(dir string) (string, error) {
	b, err := artifact.ReadInside(dir, "RETRIEVAL-RECEIPT.json", 4<<20)
	if err != nil {
		return "", err
	}
	return artifact.SHA256Hex(b), nil
}
