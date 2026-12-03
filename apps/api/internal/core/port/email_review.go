package port

import (
	"cash-flow/internal/core/domain"
	"context"
	"time"
)

//go:generate mockgen -source=email_review.go -destination=mock/email_review.go -package=mock

// EmailReviewRepository stores the manual reads of the admin panel and their candidates (migration 000057)
type EmailReviewRepository interface {
	// Bounds turns days of the person's time zone into instants: [start of from, start of the day after to)
	Bounds(ctx context.Context, userID string, from, to time.Time) (*domain.DayBounds, error)
	// Today is today in the person's time zone (YYYY-MM-DD) and the zone
	Today(ctx context.Context, userID string) (string, string, error)
	Accounts(ctx context.Context, userID string) ([]domain.EmailReviewAccount, error)
	Create(ctx context.Context, review *domain.EmailReview) error
	// SetJobs records how many jobs were enqueued; it closes the review if they all finished already
	SetJobs(ctx context.Context, id int64, total int) error
	Fail(ctx context.Context, id int64, reason string) error
	List(ctx context.Context, userID string, limit int) ([]domain.EmailReview, error)
	Get(ctx context.Context, id int64) (*domain.EmailReview, error)
	// Items are the candidates with their account and whether the person already has that email as a transaction
	Items(ctx context.Context, id int64) ([]domain.EmailReviewItem, error)
	// Claim moves a review to `to` atomically: to applying only from ready; to discarded from reading or ready.
	// false if it was not in one of those states
	Claim(ctx context.Context, id int64, to string) (bool, error)
	// Close stores the result, leaves the review in `status` and deletes its candidates
	Close(ctx context.Context, id int64, status string, result *domain.EmailReviewResult) error
	// Reopen puts a review back to ready when applying it failed
	Reopen(ctx context.Context, id int64, reason string) error
}

// EmailReviewService is the "Leer correos" section of a person in the admin panel. Admin only and audited.
type EmailReviewService interface {
	Overview(ctx context.Context, userID string) (*domain.EmailReviewOverview, error)
	Create(ctx context.Context, adminID, userID string, req domain.EmailReviewRequest) (*domain.EmailReview, error)
	Detail(ctx context.Context, userID string, reviewID int64) (*domain.EmailReviewDetail, error)
	Apply(ctx context.Context, adminID, userID string, reviewID int64, req domain.EmailReviewApply) (*domain.EmailReviewResult, error)
	Discard(ctx context.Context, adminID, userID string, reviewID int64) error
}
