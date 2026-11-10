package runner

// BillingCertainty says whether the tariff of the requested profile may be applied to an attempt.
type BillingCertainty string

const (
	BillingChargeable BillingCertainty = "chargeable"  // proven billable: price the counters
	BillingFreeProven BillingCertainty = "free_proven" // proven free: settles zero
	BillingUncertain  BillingCertainty = "uncertain"   // cannot be proven: cost unknown, reserve stays held
)

// Billing evidence values (an enum, never free text).
const (
	EvidenceStopOK                 = "stop_ok"
	EvidenceStopOther              = "stop_other"
	EvidenceRefusalEarlyFree       = "refusal_early_free"
	EvidenceRefusalEarlyBilled     = "refusal_early_billed"
	EvidenceRefusalMidOutput       = "refusal_mid_output"
	EvidenceRefusalUnknownCategory = "refusal_unknown_category"
	EvidenceNoRequest              = "no_request"
	EvidenceCancelledAfterSend     = "cancelled_after_send"
	EvidenceHTTPErrorUnproven      = "http_error_unproven"
	EvidenceModelMismatch          = "model_mismatch"
	EvidenceFallbackMarker         = "fallback_marker"
	EvidenceUsageIncomplete        = "usage_incomplete"
	EvidenceInvalidBasis           = "invalid_basis"
	EvidenceNonstandardTier        = "nonstandard_tier"
)

// BillingBasis is the typed billing statement of one attempt.
type BillingBasis struct {
	Certainty BillingCertainty `json:"certainty,omitempty"`
	Policy    string           `json:"policy,omitempty"`
	Evidence  string           `json:"evidence,omitempty"`
}

const maxPolicyBytes = 128

// allowedEvidence lists, per certainty, the evidence values that can support it.
var allowedEvidence = map[BillingCertainty]map[string]bool{
	BillingChargeable: {EvidenceStopOK: true, EvidenceStopOther: true, EvidenceRefusalEarlyBilled: true, EvidenceRefusalMidOutput: true},
	BillingFreeProven: {EvidenceNoRequest: true, EvidenceRefusalEarlyFree: true},
	BillingUncertain: {EvidenceRefusalUnknownCategory: true, EvidenceCancelledAfterSend: true, EvidenceHTTPErrorUnproven: true,
		EvidenceModelMismatch: true, EvidenceFallbackMarker: true, EvidenceNonstandardTier: true, EvidenceUsageIncomplete: true, EvidenceInvalidBasis: true},
}

// Validate reports whether the Certainty x Evidence pair is allowed (and Policy is a short
// token). A nil basis is legacy and valid; a present but empty or inconsistent basis is not,
// and callers must treat it as uncertain, never as legacy. Errors wrap ErrUsage.
func (b *BillingBasis) Validate() error {
	if b == nil {
		return nil
	}
	if len(b.Policy) > maxPolicyBytes {
		return usageErr("billing policy too long")
	}
	if !allowedEvidence[b.Certainty][b.Evidence] {
		return usageErr("billing certainty and evidence do not match")
	}
	return nil
}
