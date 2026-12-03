package repository

import (
	"cash-flow/internal/adapter/storage/postgres"
	"cash-flow/internal/core/domain"
	"cash-flow/internal/mappers"
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// EmailReviewRepository stores the manual reads of the admin panel (migration 000057)
type EmailReviewRepository struct {
	db *postgres.DB
}

// NewEmailReviewRepository creates a new EmailReviewRepository instance
func NewEmailReviewRepository(db *postgres.DB) *EmailReviewRepository {
	return &EmailReviewRepository{db: db}
}

// Today is today in the person's zone (user_timezone: user_extra.utc_offset, UTC when there is none)
func (r *EmailReviewRepository) Today(ctx context.Context, userID string) (string, string, error) {
	var today time.Time
	var zone string
	err := r.db.QueryRow(ctx, `SELECT (now() AT TIME ZONE user_timezone($1))::date, user_timezone($1)
WHERE EXISTS (SELECT 1 FROM users WHERE id = $1)`, userID).Scan(&today, &zone)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", domain.ErrDataNotFound
	}
	if err != nil {
		return "", "", mappers.MapPostgresErrorCode(err)
	}
	return today.Format(time.DateOnly), zone, nil
}

// Bounds: the start of `from` and the start of the day after `to`, both in the person's zone, as instants
func (r *EmailReviewRepository) Bounds(ctx context.Context, userID string, from, to time.Time) (*domain.DayBounds, error) {
	var b domain.DayBounds
	var today time.Time
	err := r.db.QueryRow(ctx, `SELECT ($2::date)::timestamp AT TIME ZONE user_timezone($1),
  ($3::date + 1)::timestamp AT TIME ZONE user_timezone($1),
  (now() AT TIME ZONE user_timezone($1))::date, user_timezone($1)`,
		userID, from.Format(time.DateOnly), to.Format(time.DateOnly)).Scan(&b.Since, &b.Until, &today, &b.Zone)
	if err != nil {
		return nil, mappers.MapPostgresErrorCode(err)
	}
	b.Today = today.Format(time.DateOnly)
	return &b, nil
}

// Accounts: the person's accounts tied to a connection and a bank with senders. Broken = the connection cannot
// be read now (error, inactive or without tokens): it is listed but cannot be picked.
func (r *EmailReviewRepository) Accounts(ctx context.Context, userID string) ([]domain.EmailReviewAccount, error) {
	rows, err := r.db.Query(ctx, `SELECT a.id, coalesce(a.name, ''), coalesce(b.name, ''), coalesce(a.currency, ''),
  coalesce(e.provider, ''), coalesce(e.email, ''),
  (e.error IS NOT NULL OR e.active = false OR e.access_token IS NULL OR e.refresh_token IS NULL)
FROM accounts a
JOIN banks b ON a.bank_id = b.id AND a.user_id = b.user_id
JOIN emails e ON a.email_id = e.id AND a.user_id = e.user_id
WHERE a.user_id = $1 AND bank_effective_senders(b.catalog_id, b.email) <> ''
ORDER BY b.name, a.name, a.id`, userID)
	if err != nil {
		return nil, mappers.MapPostgresErrorCode(err)
	}
	defer rows.Close()
	accounts := []domain.EmailReviewAccount{}
	for rows.Next() {
		var a domain.EmailReviewAccount
		var address string
		if err = rows.Scan(&a.ID, &a.Name, &a.Bank, &a.Currency, &a.Provider, &address, &a.Broken); err != nil {
			return nil, mappers.MapPostgresErrorCode(err)
		}
		a.Connection = domain.MaskEmail(address)
		accounts = append(accounts, a)
	}
	return accounts, mappers.MapPostgresErrorCode(rows.Err())
}

// Create stores a review in "reading"
func (r *EmailReviewRepository) Create(ctx context.Context, review *domain.EmailReview) error {
	err := r.db.QueryRow(ctx, `INSERT INTO email_reviews (user_id, admin_id, from_day, to_day, since, until, reprocess,
  consent_note, status) VALUES ($1, $2, $3::date, $4::date, $5, $6, $7, $8, $9) RETURNING id, created_at`,
		review.UserID, review.AdminID, review.From, review.To, review.Since, review.Until, review.Reprocess,
		review.ConsentNote, review.Status).Scan(&review.ID, &review.CreatedAt)
	return mappers.MapPostgresErrorCode(err)
}

// SetJobs records the jobs enqueued; if the worker finished them all already, the review is closed here
// (the worker closes it only when jobs_total is known)
func (r *EmailReviewRepository) SetJobs(ctx context.Context, id int64, total int) error {
	_, err := r.db.Exec(ctx, `UPDATE email_reviews SET jobs_total = $2,
  status = CASE WHEN status = 'reading' AND jobs_done + jobs_failed >= $2
    THEN CASE WHEN jobs_done > 0 THEN 'ready' ELSE 'failed' END ELSE status END,
  updated_at = now()
WHERE id = $1`, id, total)
	return mappers.MapPostgresErrorCode(err)
}

// Fail leaves a review that could not start as failed
func (r *EmailReviewRepository) Fail(ctx context.Context, id int64, reason string) error {
	_, err := r.db.Exec(ctx, `UPDATE email_reviews SET status = 'failed', last_error = left($2, 1000), updated_at = now()
WHERE id = $1 AND status = 'reading'`, id, reason)
	return mappers.MapPostgresErrorCode(err)
}

const reviewColumns = `id, user_id, admin_id, to_char(from_day, 'YYYY-MM-DD'), to_char(to_day, 'YYYY-MM-DD'), since, until,
  reprocess, consent_note, status, jobs_total, jobs_done, jobs_failed, listed, skipped_seen, extracted,
  no_transaction, failed_messages, approved, created, skipped, last_error, created_at, decided_at`

func scanReview(row pgx.Row) (*domain.EmailReview, error) {
	var v domain.EmailReview
	err := row.Scan(&v.ID, &v.UserID, &v.AdminID, &v.From, &v.To, &v.Since, &v.Until, &v.Reprocess, &v.ConsentNote,
		&v.Status, &v.JobsTotal, &v.JobsDone, &v.JobsFailed, &v.Listed, &v.SkippedSeen, &v.Extracted,
		&v.NoTransaction, &v.FailedMessages, &v.Approved, &v.Created, &v.Skipped, &v.LastError, &v.CreatedAt,
		&v.DecidedAt)
	return &v, err
}

// List: the latest reviews of a person, newest first
func (r *EmailReviewRepository) List(ctx context.Context, userID string, limit int) ([]domain.EmailReview, error) {
	rows, err := r.db.Query(ctx, `SELECT `+reviewColumns+` FROM email_reviews WHERE user_id = $1
ORDER BY created_at DESC, id DESC LIMIT $2`, userID, limit)
	if err != nil {
		return nil, mappers.MapPostgresErrorCode(err)
	}
	defer rows.Close()
	reviews := []domain.EmailReview{}
	for rows.Next() {
		review, sErr := scanReview(rows)
		if sErr != nil {
			return nil, mappers.MapPostgresErrorCode(sErr)
		}
		reviews = append(reviews, *review)
	}
	return reviews, mappers.MapPostgresErrorCode(rows.Err())
}

// Get one review
func (r *EmailReviewRepository) Get(ctx context.Context, id int64) (*domain.EmailReview, error) {
	review, err := scanReview(r.db.QueryRow(ctx, `SELECT `+reviewColumns+` FROM email_reviews WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrDataNotFound
	}
	if err != nil {
		return nil, mappers.MapPostgresErrorCode(err)
	}
	return review, nil
}

// Items: the candidates by date, with their account (only if it is the person's) and whether that email is
// already a transaction of the person (source_message_id, the same key the insert dedupes on)
func (r *EmailReviewRepository) Items(ctx context.Context, id int64) ([]domain.EmailReviewItem, error) {
	rows, err := r.db.Query(ctx, `SELECT i.id, a.id, coalesce(a.name, ''), coalesce(a.currency, ''), i.description,
  i.expense, i.amount, i.date, i.should_verify, i.card_payment, i.source_message_id, i.source_account_hint,
  CASE WHEN EXISTS (SELECT 1 FROM transactions t WHERE t.user_id = rv.user_id AND t.source_message_id = i.source_message_id)
         THEN 'exists'
       WHEN a.id IS NULL THEN 'no_account'
       ELSE 'new' END
FROM email_review_items i
JOIN email_reviews rv ON rv.id = i.review_id
LEFT JOIN accounts a ON a.id = i.account_id AND a.user_id = rv.user_id
WHERE i.review_id = $1
ORDER BY i.date, i.id`, id)
	if err != nil {
		return nil, mappers.MapPostgresErrorCode(err)
	}
	defer rows.Close()
	items := []domain.EmailReviewItem{}
	for rows.Next() {
		var it domain.EmailReviewItem
		var accountID *int64
		if err = rows.Scan(&it.ID, &accountID, &it.AccountName, &it.Currency, &it.Description, &it.Expense, &it.Amount,
			&it.Date, &it.ShouldVerify, &it.CardPayment, &it.SourceMessageID, &it.SourceAccountHint, &it.State); err != nil {
			return nil, mappers.MapPostgresErrorCode(err)
		}
		if accountID != nil {
			v := uint64(*accountID)
			it.AccountID = &v
		}
		items = append(items, it)
	}
	return items, mappers.MapPostgresErrorCode(rows.Err())
}

// Claim moves the review to `to` only from the states that allow it (one decision per review)
func (r *EmailReviewRepository) Claim(ctx context.Context, id int64, to string) (bool, error) {
	from := []string{domain.EmailReviewReady}
	if to == domain.EmailReviewDiscarded {
		from = append(from, domain.EmailReviewReading)
	}
	tag, err := r.db.Exec(ctx, `UPDATE email_reviews SET status = $2, updated_at = now()
WHERE id = $1 AND status = ANY($3)`, id, to, from)
	if err != nil {
		return false, mappers.MapPostgresErrorCode(err)
	}
	return tag.RowsAffected() == 1, nil
}

// Close stores the result and deletes the candidates: only the counts stay
func (r *EmailReviewRepository) Close(ctx context.Context, id int64, status string, result *domain.EmailReviewResult) error {
	var approved, created, skipped *int
	if result != nil {
		approved, created, skipped = &result.Approved, &result.Created, &result.Skipped
	}
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return mappers.MapPostgresErrorCode(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `UPDATE email_reviews SET status = $2, approved = $3, created = $4, skipped = $5,
  decided_at = now(), updated_at = now() WHERE id = $1`, id, status, approved, created, skipped); err != nil {
		return mappers.MapPostgresErrorCode(err)
	}
	if _, err = tx.Exec(ctx, `DELETE FROM email_review_items WHERE review_id = $1`, id); err != nil {
		return mappers.MapPostgresErrorCode(err)
	}
	return mappers.MapPostgresErrorCode(tx.Commit(ctx))
}

// Reopen: applying failed, the admin can try again
func (r *EmailReviewRepository) Reopen(ctx context.Context, id int64, reason string) error {
	_, err := r.db.Exec(ctx, `UPDATE email_reviews SET status = 'ready', last_error = left($2, 1000), updated_at = now()
WHERE id = $1 AND status = 'applying'`, id, reason)
	return mappers.MapPostgresErrorCode(err)
}
