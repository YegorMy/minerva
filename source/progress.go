package source

import "context"

type Phase string

const (
	Discovering Phase = "discovering"
	Capturing   Phase = "capturing"
	Inspecting  Phase = "inspecting"
	Storing     Phase = "storing"
	Importing   Phase = "importing"
)

// Progress describes measured work within one phase. Zero totals mean unknown;
// callers must not turn unknown totals into an estimated percentage or ETA.
// File is a relative source path, never transcript content or a symlink target.
type Progress struct {
	Phase      Phase
	File       string
	FilesDone  int64
	FilesTotal int64
	BytesDone  int64
	BytesTotal int64
	Records    int64
	Entries    int64
}

type progressKey struct{}
type byteProgressKey struct{}

// WithProgress installs a request-scoped observer without coupling adapters to a
// terminal or logger. Observers run synchronously and should be fast/nonblocking.
func WithProgress(ctx context.Context, observer func(Progress)) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, progressKey{}, observer)
}

func ReportProgress(ctx context.Context, p Progress) {
	if observer, ok := ctx.Value(progressKey{}).(func(Progress)); ok {
		observer(p)
	}
}

func withByteProgress(ctx context.Context, observer func(int64)) context.Context {
	return context.WithValue(ctx, byteProgressKey{}, observer)
}

func reportBytes(ctx context.Context, n int64) {
	if observer, ok := ctx.Value(byteProgressKey{}).(func(int64)); ok {
		observer(n)
	}
}

// InspectionProgress keeps provider-independent progress accounting. All input
// files must be frozen; records count validated JSONL records, not model tokens.
type InspectionProgress struct {
	ctx           context.Context
	state         Progress
	previousBytes int64
}

func StartInspection(ctx context.Context, files []File) *InspectionProgress {
	p := &InspectionProgress{ctx: ctx, state: Progress{Phase: Inspecting, FilesTotal: int64(len(files))}}
	for _, f := range files {
		p.state.BytesTotal += f.Size
	}
	ReportProgress(ctx, p.state)
	return p
}

func (p *InspectionProgress) StartFile(file File) {
	p.state.File = file.Path
	ReportProgress(p.ctx, p.state)
}

func (p *InspectionProgress) Record(bytesRead int64) {
	p.state.Records++
	p.state.BytesDone = p.previousBytes + bytesRead
	if p.state.Records%256 == 0 {
		ReportProgress(p.ctx, p.state)
	}
}

func (p *InspectionProgress) FinishFile(file File) {
	p.previousBytes += file.Size
	p.state.BytesDone = p.previousBytes
	p.state.FilesDone++
	ReportProgress(p.ctx, p.state)
}
