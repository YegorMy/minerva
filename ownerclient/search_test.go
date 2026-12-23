package ownerclient_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/ownerclient"
)

func TestMissingOwnerNeverOpensStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	client, err := ownerclient.Open(t.Context(), dir)
	if client != nil || !errors.Is(err, ownerclient.ErrUnavailable) {
		t.Fatal(client, err)
	}
	if _, err = os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
