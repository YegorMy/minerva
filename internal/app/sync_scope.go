package app

import (
	"context"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

type classifiedFile struct {
	stamp string
	class source.SessionClass
}

// Keep only the last selection for each provider. Exclusions never create
// durable inputs. A verification pass reads the headers again.
func (s *Service) mainSessionFiles(ctx context.Context, provider string, classifier source.SessionClassifier, files []source.SyncFile, counts *model.SyncFiles, opts model.SyncOptions) ([]source.SyncFile, error) {
	if s.sessionClasses == nil {
		s.sessionClasses = make(map[string]map[string]classifiedFile)
	}
	previous := s.sessionClasses[provider]
	current := make(map[string]classifiedFile, len(files))
	selected := files[:0]
	var firstErr error
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return selected, err
		}
		item, ok := previous[file.Path]
		if !ok || item.stamp != file.Stamp || opts.Mode == model.SyncVerify {
			class, err := classifier.SessionClass(ctx, file.Path, file.Path)
			if err != nil {
				counts.Failed++
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if opts.OnInput != nil && class != source.MainSession {
				id := Identity("sync-file", file.Path)
				if class == source.UnclassifiedSession {
					opts.OnInput(id, "deferred", "unclassified_header")
				} else {
					opts.OnInput(id, "excluded", "subagent")
				}
			}
			item = classifiedFile{stamp: file.Stamp, class: class}
		}
		if item.class != source.UnclassifiedSession {
			current[file.Path] = item
		}
		if item.class == source.MainSession {
			selected = append(selected, file)
		} else {
			countExcluded(counts, item.class)
		}
	}
	s.sessionClasses[provider] = current
	return selected, firstErr
}

func countExcluded(counts *model.SyncFiles, class source.SessionClass) {
	if class == source.SubagentSession {
		counts.ExcludedSubagents++
	} else {
		counts.Unclassified++
	}
}
