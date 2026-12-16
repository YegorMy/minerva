// Package migrations contains the versioned SQLite schema shipped with Minerva.
package migrations

import _ "embed"

const Version = 39

//go:embed 001_initial.sql
var Initial string

//go:embed 002_occurrence_order.sql
var occurrenceOrder string

//go:embed 003_contexts.sql
var contexts string

//go:embed 004_index.sql
var index string

//go:embed 005_beliefs.sql
var beliefs string

//go:embed 006_extraction_jobs.sql
var extractionJobs string

//go:embed 007_extraction_stage.sql
var extractionStage string

//go:embed 008_extraction_outcomes.sql
var extractionOutcomes string

//go:embed 009_extraction_apply.sql
var extractionApply string

//go:embed 010_job_plan.sql
var jobPlan string

//go:embed 011_workspace.sql
var workspace string

//go:embed 012_capture_sets.sql
var captureSets string

//go:embed 013_belief_scan_index.sql
var beliefScanIndex string

// DropLegacyMemory removes the version-4 memory tables. It is NOT part of Ordered: the storage
// layer runs it after transferring their rows into the belief tables, inside the same
// transaction as the 005 schema.
//
//go:embed 005_drop_legacy_memory.sql
var DropLegacyMemory string

//go:embed 014_sync_inputs.sql
var syncInputs string

//go:embed 015_source_history.sql
var sourceHistory string

//go:embed 016_session_arrival.sql
var sessionArrival string

//go:embed 017_sync_file_checks.sql
var syncFileChecks string

//go:embed 018_sync_cursor.sql
var syncCursor string

//go:embed 019_evidence_reuse.sql
var evidenceReuse string

//go:embed 020_evidence_changes.sql
var evidenceChanges string

//go:embed 021_heap.sql
var heap string

//go:embed 022_heap_terms.sql
var heapTerms string

//go:embed 023_heap_sizes.sql
var heapSizes string

//go:embed 024_owner_contexts.sql
var ownerContexts string

//go:embed 025_owner_context_marks.sql
var ownerMarks string

//go:embed 026_context_notes.sql
var contextNotes string

//go:embed 027_task_tags.sql
var taskTags string

//go:embed 028_task_links.sql
var taskLinks string

//go:embed 029_project_notes.sql
var projectNotes string

//go:embed 030_task_transitions.sql
var taskTransitions string

//go:embed 031_memory_cards.sql
var memoryCards string

//go:embed 032_memo_pins.sql
var memoPins string

//go:embed 033_evidence_coordinates.sql
var evidenceCoordinates string

//go:embed 034_evidence_manifest_buckets.sql
var evidenceManifestBuckets string

//go:embed 035_area_graph.sql
var areaGraph string

//go:embed 036_item_placements.sql
var itemPlacements string

//go:embed 037_space_tags.sql
var spaceTags string

//go:embed 038_journal_turn_events.sql
var journalTurnEvents string

//go:embed 039_journal_areas.sql
var journalAreas string

var Ordered = []string{Initial, occurrenceOrder, contexts, index, beliefs, extractionJobs, extractionStage, extractionOutcomes, extractionApply, jobPlan, workspace, captureSets, beliefScanIndex, syncInputs, sourceHistory, sessionArrival, syncFileChecks, syncCursor, evidenceReuse, evidenceChanges, heap, heapTerms, heapSizes, ownerContexts, ownerMarks, contextNotes, taskTags, taskLinks, projectNotes, taskTransitions, memoryCards, memoPins, evidenceCoordinates, evidenceManifestBuckets, areaGraph, itemPlacements, spaceTags, journalTurnEvents, journalAreas}
