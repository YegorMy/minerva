package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/YegorMy/minerva/source"
	"github.com/mattn/go-isatty"
	"golang.org/x/sys/unix"
)

type progressDisplay struct {
	mu       sync.Mutex
	state    source.Progress
	writer   io.Writer
	action   string
	animated bool
	width    int
	started  time.Time
	frame    int
	disabled bool
	notify   chan struct{}
	done     chan struct{}
	stopped  chan struct{}
	once     sync.Once
}

// startProgress keeps every human-readable update on stderr. auto animates on
// terminals and emits periodic plain lines elsewhere; never is completely silent.
func startProgress(ctx context.Context, writer io.Writer, action, mode string) (context.Context, func(error)) {
	if mode == "never" || writer == nil {
		return ctx, func(error) {}
	}
	terminal := false
	width := 80
	if file, ok := writer.(*os.File); ok {
		terminal = isatty.IsTerminal(file.Fd()) && os.Getenv("TERM") != "dumb"
		if size, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ); err == nil && size.Col > 0 {
			width = int(size.Col)
		}
	}
	p := &progressDisplay{writer: writer, action: action, animated: mode == "always" || terminal, width: width, started: time.Now(), notify: make(chan struct{}, 1), done: make(chan struct{}), stopped: make(chan struct{})}
	p.render(time.Now(), "")
	go p.run()
	return source.WithProgress(ctx, p.update), func(err error) {
		p.once.Do(func() {
			close(p.done)
			<-p.stopped
			status := "complete"
			if err != nil {
				status = "failed"
				if errors.Is(err, context.Canceled) {
					status = "cancelled"
				}
			}
			p.render(time.Now(), status)
		})
	}
}

func (p *progressDisplay) update(state source.Progress) {
	p.mu.Lock()
	changed := p.state.Phase != state.Phase
	p.state = state
	p.mu.Unlock()
	if changed {
		select {
		case p.notify <- struct{}{}:
		default:
		}
	}
}

func (p *progressDisplay) run() {
	defer close(p.stopped)
	interval := 2 * time.Second
	if p.animated {
		interval = 100 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case now := <-ticker.C:
			p.render(now, "")
		case <-p.notify:
			p.render(time.Now(), "")
		}
	}
}

func (p *progressDisplay) render(now time.Time, status string) {
	if p.disabled {
		return
	}
	p.mu.Lock()
	state := p.state
	p.mu.Unlock()
	label := "Preparing inspection"
	if p.action == "import" {
		label = "Preparing import"
	}
	switch state.Phase {
	case source.Discovering:
		label = "Scanning sources"
	case source.Capturing:
		label = "Capturing snapshot"
	case source.Inspecting:
		label = "Inspecting records"
	case source.Storing:
		label = "Storing source artifacts"
	case source.Importing:
		label = "Importing events"
	}
	if status != "" {
		label = "Inspection " + status
		if p.action == "import" {
			label = "Import " + status
		}
	}
	parts := []string{label}
	if state.Phase == source.Discovering {
		parts = append(parts, fmt.Sprintf("%d entries scanned, %d files found", state.Entries, state.FilesDone))
	} else if state.FilesTotal > 0 {
		parts = append(parts, fmt.Sprintf("%d/%d files", state.FilesDone, state.FilesTotal))
	}
	if state.BytesTotal > 0 {
		parts = append(parts, fmt.Sprintf("%s/%s", formatBytes(state.BytesDone), formatBytes(state.BytesTotal)))
	} else if state.BytesDone > 0 {
		parts = append(parts, formatBytes(state.BytesDone))
	}
	if state.Records > 0 {
		unit := "records checked"
		if state.Phase == source.Importing {
			unit = "events processed"
		}
		parts = append(parts, fmt.Sprintf("%d %s", state.Records, unit))
	}
	parts = append(parts, now.Sub(p.started).Round(time.Second).String())
	if status == "" && state.File != "" {
		parts = append(parts, safeFilename(state.File))
	}
	text := strings.Join(parts, " | ")
	var err error
	if p.animated {
		prefix := "  "
		if status == "" {
			prefix = string("|/-\\"[p.frame%4]) + " "
			p.frame++
		}
		// Leave a column unused so carriage-return updates cannot wrap normally.
		text = truncateProgress(prefix+text, p.width-1)
		ending := ""
		if status != "" {
			ending = "\n"
		}
		_, err = fmt.Fprintf(p.writer, "\r\x1b[2K%s%s", text, ending)
	} else {
		_, err = fmt.Fprintf(p.writer, "minerva: %s\n", text)
	}
	if err != nil {
		p.disabled = true
	} // Optional UI errors never corrupt stdout/data.
}

func formatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n)
	for _, unit := range []string{"KiB", "MiB", "GiB", "TiB"} {
		value /= 1024
		if value < 1024 || unit == "TiB" {
			return fmt.Sprintf("%.1f %s", value, unit)
		}
	}
	return ""
}

func safeFilename(path string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, filepath.Base(path))
}

func truncateProgress(text string, limit int) string {
	if limit < 1 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	if limit < 4 {
		return string(runes[:limit])
	}
	return string(runes[:limit-3]) + "..."
}
