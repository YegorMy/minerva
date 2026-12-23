package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
)

type queueDocument struct {
	Kind           string `json:"kind"`
	GeneratedAt    string `json:"generated_at"`
	QualityChecked bool   `json:"quality_checked"`
	model.JobQueue
}

func runExtractQueue(args []string, data string, out io.Writer) error {
	var o commandOptions
	f := commandFlags("extract queue", &o)
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return writeHelp(out, "extract queue")
	} else if err != nil || f.NArg() != 0 {
		return refuse(out, "invalid", "", "invalid arguments; run minerva extract queue --help")
	}
	if o.space == "" || o.jobID == "" || len(o.space) > 256 {
		return refuse(out, "invalid", "", "--space and --job are required; space must fit 256 bytes")
	}
	if o.reportPath != "" {
		if info, err := os.Stat(filepath.Dir(o.reportPath)); err != nil || !info.IsDir() {
			return refuse(out, "invalid", "", "--report: the directory does not exist")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ro, err := sqlite.OpenReadOnly(ctx, data, nil)
	if err != nil {
		return failure(out, err)
	}
	defer ro.Close()
	q, err := ro.ReadJobQueue(ctx, cliAuth, o.jobID)
	if err != nil {
		return failure(out, err)
	}
	if q.SpaceID != o.space {
		return failure(out, model.ErrDenied)
	}
	doc := queueDocument{Kind: "extract-queue/1", GeneratedAt: time.Now().UTC().Format(time.RFC3339), JobQueue: q}
	b, err := json.Marshal(doc)
	if err != nil {
		return failure(out, err)
	}
	b = append(b, '\n')
	if o.reportPath != "" {
		if err = writeReportFile(o.reportPath, b); err != nil {
			return failure(out, errors.New("cannot write --report"))
		}
	}
	_, err = out.Write(b)
	return err
}
