package domain

import (
	"cash-flow/internal/utils"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Manual read of emails by date range from the admin panel (migration 000057). The admin picks days (in the
// person's time zone) and accounts; the worker reads that range and leaves candidates without creating anything;
// the admin chooses which ones become transactions. Only when the person asked for it: the Privacy Policy (§4)
// says nobody reads Gmail data without the person's explicit consent.

const (
	EmailReviewReading   = "reading"
	EmailReviewReady     = "ready"
	EmailReviewApplying  = "applying"
	EmailReviewApplied   = "applied"
	EmailReviewDiscarded = "discarded"
	EmailReviewFailed    = "failed"
	EmailReviewExpired   = "expired"

	// EmailReviewMaxDays caps one review: Gmail quota and one model call per email
	EmailReviewMaxDays = 92
	// EmailReviewConsentMax is the length of the note about how the person asked for the review
	EmailReviewConsentMax = 300

	// Item states for the admin: new, already a transaction of the person, or without an account
	EmailReviewItemNew       = "new"
	EmailReviewItemExists    = "exists"
	EmailReviewItemNoAccount = "no_account"

	AdminActionEmailReviewCreate  = "email_review_create"
	AdminActionEmailReviewApply   = "email_review_apply"
	AdminActionEmailReviewDiscard = "email_review_discard"
)

// EmailReviewRequest is what the admin asks for. Days are YYYY-MM-DD in the person's time zone.
type EmailReviewRequest struct {
	AccountIDs  []uint64 `json:"account_ids" binding:"required,min=1,max=50"`
	From        string   `json:"from" binding:"required"`
	To          string   `json:"to" binding:"required"`
	Reprocess   bool     `json:"reprocess"`
	ConsentNote string   `json:"consent_note" binding:"required"`
}

// Validate checks the days against "today" of the person (YYYY-MM-DD) and returns them parsed
func (r *EmailReviewRequest) Validate(today string) (time.Time, time.Time, error) {
	from, errFrom := time.Parse(time.DateOnly, r.From)
	to, errTo := time.Parse(time.DateOnly, r.To)
	now, errNow := time.Parse(time.DateOnly, today)
	if errFrom != nil || errTo != nil || errNow != nil {
		return time.Time{}, time.Time{}, ErrEmailReviewRange
	}
	if to.Before(from) || to.After(now) || int(to.Sub(from).Hours()/24)+1 > EmailReviewMaxDays {
		return time.Time{}, time.Time{}, ErrEmailReviewRange
	}
	note := strings.TrimSpace(r.ConsentNote)
	if note == "" || len([]rune(note)) > EmailReviewConsentMax {
		return time.Time{}, time.Time{}, ErrEmailReviewConsent
	}
	r.ConsentNote = note
	return from, to, nil
}

// DayBounds are the instants of a range of days in the person's time zone: [Since, Until)
type DayBounds struct {
	Since time.Time
	Until time.Time
	Today string // today in the person's time zone (YYYY-MM-DD)
	Zone  string
}

// EmailReview is a manual read and its counts
type EmailReview struct {
	ID             int64      `json:"id"`
	UserID         string     `json:"user_id"`
	AdminID        string     `json:"-"`
	From           string     `json:"from"`
	To             string     `json:"to"`
	Since          time.Time  `json:"since"`
	Until          time.Time  `json:"until"`
	Reprocess      bool       `json:"reprocess"`
	ConsentNote    string     `json:"consent_note"`
	Status         string     `json:"status"`
	JobsTotal      int        `json:"jobs_total"`
	JobsDone       int        `json:"jobs_done"`
	JobsFailed     int        `json:"jobs_failed"`
	Listed         int        `json:"listed"`
	SkippedSeen    int        `json:"skipped_seen"`
	Extracted      int        `json:"extracted"`
	NoTransaction  int        `json:"no_transaction"`
	FailedMessages int        `json:"failed_messages"`
	Approved       *int       `json:"approved"`
	Created        *int       `json:"created"`
	Skipped        *int       `json:"skipped"`
	LastError      *string    `json:"last_error"`
	CreatedAt      time.Time  `json:"created_at"`
	DecidedAt      *time.Time `json:"decided_at"`
}

// Open says whether the admin can still decide on it
func (r *EmailReview) Open() bool {
	return r.Status == EmailReviewReady
}

// EmailReviewItem is a candidate transaction read in a review
type EmailReviewItem struct {
	ID                int64           `json:"id"`
	AccountID         *uint64         `json:"account_id"`
	AccountName       string          `json:"account_name"`
	Currency          string          `json:"currency"`
	Description       string          `json:"description"`
	Expense           bool            `json:"expense"`
	Amount            decimal.Decimal `json:"amount"`
	Date              time.Time       `json:"date"`
	ShouldVerify      bool            `json:"should_verify"`
	CardPayment       bool            `json:"card_payment"`
	SourceMessageID   string          `json:"-"`
	SourceAccountHint *string         `json:"-"`
	State             string          `json:"state"`
}

// Transaction is the transaction the email worker would have created (same mapping as /transactions/admin/create)
func (i EmailReviewItem) Transaction(userID string) Transaction {
	messageID := i.SourceMessageID
	amount, _ := i.Amount.Float64()
	t := Transaction{
		UserID:           userID,
		Description:      utils.Capitalize(i.Description),
		Expense:          i.Expense,
		Amount:           amount,
		Date:             i.Date,
		ShouldVerify:     i.ShouldVerify,
		Account:          Account{ID: *i.AccountID},
		Automated:        true,
		SourceMessageID:  &messageID,
		NeedsCounterpart: i.CardPayment,
	}
	if i.SourceAccountHint != nil && IsAccountDigits(*i.SourceAccountHint) {
		hint := *i.SourceAccountHint
		t.SourceAccountHint = &hint
	}
	return t
}

// EmailReviewDetail is a review with its candidates (only while it is open)
type EmailReviewDetail struct {
	Review EmailReview       `json:"review"`
	Items  []EmailReviewItem `json:"items"`
}

// EmailReviewAccount is an account of the person that is read from email (the form of the panel)
type EmailReviewAccount struct {
	ID         uint64 `json:"id"`
	Name       string `json:"name"`
	Bank       string `json:"bank"`
	Currency   string `json:"currency"`
	Provider   string `json:"provider"`
	Connection string `json:"connection"` // the address of the connection, masked
	Broken     bool   `json:"broken"`
}

// EmailReviewOverview is GET /admin/users/:id/email-reviews
type EmailReviewOverview struct {
	Zone     string               `json:"zone"`
	Today    string               `json:"today"`
	MaxDays  int                  `json:"max_days"`
	Accounts []EmailReviewAccount `json:"accounts"`
	Reviews  []EmailReview        `json:"reviews"`
}

// EmailReviewApply is the admin's decision: the items that become transactions (the rest are discarded)
type EmailReviewApply struct {
	ItemIDs []int64 `json:"item_ids" binding:"required,min=1,max=2000"`
}

// EmailReviewResult is the outcome of applying a review
type EmailReviewResult struct {
	Approved int `json:"approved"`
	Created  int `json:"created"`
	Skipped  int `json:"skipped"`
}
