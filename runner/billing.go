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
)

// BillingBasis is the typed billing statement of one attempt.
type BillingBasis struct {
	Certainty BillingCertainty `json:"certainty,omitempty"`
	Policy    string           `json:"policy,omitempty"`
	Evidence  string           `json:"evidence,omitempty"`
}

// Validate reports whether the Certainty x Evidence pair is allowed. STUB.
func (b *BillingBasis) Validate() error { return nil }
