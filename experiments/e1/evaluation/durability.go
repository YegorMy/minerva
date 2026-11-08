package evaluation

import (
	"errors"
	"os"
	"path/filepath"

	"aluna/minerva/experiments/e1/artifact"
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

func expectedReceipt(dir string, p *Plan) (Receipt, error) {
	r := Receipt{Schema: "e1-retrieval-receipt/1", FreezeSHA256: p.FreezeSHA256, Indexes: map[string]string{}}
	b, err := artifact.ReadInside(dir, "RETRIEVAL-PLAN.json", maxResultBytes)
	if err != nil {
		return r, err
	}
	r.PlanSHA256 = artifact.SHA256Hex(b)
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

func sealPlan(dir string, p *Plan) error {
	r, err := expectedReceipt(dir, p)
	if err != nil {
		return err
	}
	var old Receipt
	if err = readJSON(dir, "RETRIEVAL-RECEIPT.json", &old); errors.Is(err, os.ErrNotExist) {
		return writeJSON(filepath.Join(dir, "RETRIEVAL-RECEIPT.json"), r)
	}
	if err != nil {
		return err
	}
	if !sameJSON(old, r) {
		return invalid()
	}
	return nil
}

func verifyReceipt(dir string, p *Plan) error {
	r, err := expectedReceipt(dir, p)
	if err != nil {
		return err
	}
	var stored Receipt
	if err = readJSON(dir, "RETRIEVAL-RECEIPT.json", &stored); err != nil {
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
