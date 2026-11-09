package main

import (
	"context"
	"io"
	"time"

	"aluna/minerva/extractcfg"
	"aluna/minerva/model"
	"aluna/minerva/morpheus"
	"aluna/minerva/pricetable"
	"aluna/minerva/report"
)

// exitError makes main return a specific exit code (RFC-014 P2.4a: 0/1/2/3).
type exitError struct {
	Code int
	Msg  string
}

func (e *exitError) Error() string { return e.Msg }

// exitCode maps an error to the process exit code.
func exitCode(err error) int { return 1 }

// extractRequest is what the extract commands hand to the driver seam after every
// pre-admission validation passed.
type extractRequest struct {
	Command, Space, JobID, DataDir string
	Scope                          []string
	Config                         *extractcfg.Parsed
	Generator                      morpheus.Generator
	Budget                         *model.BudgetLimits
	LedgerID                       string
	Price                          *pricetable.Table
	AllowHosted                    bool
	Concurrency                    int
	Now                            time.Time
}

// extractDeps are the injectable dependencies of the extract commands.
type extractDeps struct {
	Generator func(runnerConfig string, allowHosted bool) (morpheus.Generator, error)
	Now       func() time.Time
	Run       func(ctx context.Context, req extractRequest, progress io.Writer) (report.Report, error)
	Status    func(ctx context.Context, req extractRequest) (report.Report, error)
}

func prodExtractDeps() extractDeps { return extractDeps{} }
