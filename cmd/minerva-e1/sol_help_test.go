package main

import (
	"bytes"
	"context"
	"testing"
)

func TestSolHelpForms(t *testing.T) {
	for _, command := range []string{"", "export-json", "extract", "summary"} {
		for _, flag := range []string{"--help", "-h"} {
			args := []string{flag}
			if command != "" {
				args = []string{command, flag}
			}
			var out bytes.Buffer
			if err := run(context.Background(), args, &out); err != nil || out.Len() == 0 {
				t.Errorf("%v: help must succeed and be printed; err=%v stdout_bytes=%d", args, err, out.Len())
			}
		}
	}
}
