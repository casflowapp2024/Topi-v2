package service

import (
	"cash-flow/internal/core/domain"
	"cash-flow/internal/core/port"
	"context"
	"log/slog"
)

// emailReader is the part of EmailService a review needs (same accounts and groups as "leer ahora")
type emailReader interface {
	ReadEmailWindow(ctx context.Context, userID string, accountIDs []uint64, window *domain.ReadWindow) (*domain.ReadEmailResponse, error)
}

// transactionCreator creates transactions on behalf of a person (the path of the email worker)
type transactionCreator interface {
	AdminCreateTransactions(ctx context.Context, userID string, transactions domain.Transactions) (*domain.AdminCreateResult, error)
}

// EmailReviewAppService implements port.EmailReviewService (migration 000057): read a range of days of a person's
// email from the admin panel, look at what was found and choose what becomes a transaction. Only with the person's
// consent (Privacy Policy §4), with its note stored and every step audited.
type EmailReviewAppService struct {
	repo   port.EmailReviewRepository
	reader emailReader
	txs    transactionCreator
	audit  port.AdminService
}

// NewEmailReviewService creates the service
func NewEmailReviewService(repo port.EmailReviewRepository, reader emailReader, txs transactionCreator,
	audit port.AdminService) *EmailReviewAppService {
	return &EmailReviewAppService{repo: repo, reader: reader, txs: txs, audit: audit}
}

// Overview: the accounts that are read from email, today in the person's zone and the latest reviews
func (s *EmailReviewAppService) Overview(ctx context.Context, userID string) (*domain.EmailReviewOverview, error) {
	today, zone, err := s.repo.Today(ctx, userID)
	if err != nil {
		return nil, err
	}
	accounts, err := s.repo.Accounts(ctx, userID)
	if err != nil {
		return nil, err
	}
	reviews, err := s.repo.List(ctx, userID, 10)
	if err != nil {
		return nil, err
	}
	return &domain.EmailReviewOverview{Zone: zone, Today: today, MaxDays: domain.EmailReviewMaxDays,
		Accounts: accounts, Reviews: reviews}, nil
}

// Create validates the range in the person's zone, stores the review and enqueues one job per connection and sender
func (s *EmailReviewAppService) Create(ctx context.Context, adminID, userID string,
	req domain.EmailReviewRequest) (*domain.EmailReview, error) {
	today, _, err := s.repo.Today(ctx, userID)
	if err != nil {
		return nil, err
	}
	from, to, err := req.Validate(today)
	if err != nil {
		return nil, err
	}
	if err = s.ownsAccounts(ctx, userID, req.AccountIDs); err != nil {
		return nil, err
	}
	bounds, err := s.repo.Bounds(ctx, userID, from, to)
	if err != nil {
		return nil, err
	}

	review := &domain.EmailReview{UserID: userID, AdminID: adminID, From: req.From, To: req.To,
		Since: bounds.Since, Until: bounds.Until, Reprocess: req.Reprocess, ConsentNote: req.ConsentNote,
		Status: domain.EmailReviewReading}
	if err = s.repo.Create(ctx, review); err != nil {
		return nil, err
	}
	if err = s.audit.Audit(ctx, domain.AdminAudit{AdminID: adminID, Action: domain.AdminActionEmailReviewCreate,
		Target: userID, Detail: map[string]any{"review_id": review.ID, "from": req.From, "to": req.To,
			"accounts": len(req.AccountIDs), "reprocess": req.Reprocess}}); err != nil {
		_ = s.repo.Fail(ctx, review.ID, "audit")
		return nil, err
	}

	window := &domain.ReadWindow{ReviewID: review.ID, Since: bounds.Since, Until: bounds.Until, Reprocess: req.Reprocess}
	rsp, err := s.reader.ReadEmailWindow(context.WithoutCancel(ctx), userID, req.AccountIDs, window)
	if err != nil {
		_ = s.repo.Fail(ctx, review.ID, err.Error())
		return nil, err
	}
	enqueued := 0
	for _, read := range rsp.Reads {
		if read.MessageID != nil && read.Error == "" {
			enqueued++
		}
	}
	if enqueued == 0 {
		_ = s.repo.Fail(ctx, review.ID, "no se encoló ninguna lectura")
		return nil, domain.ErrEmailReviewNothingRead
	}
	if err = s.repo.SetJobs(ctx, review.ID, enqueued); err != nil {
		return nil, err
	}
	return s.repo.Get(ctx, review.ID)
}

// ownsAccounts: every requested account is of the person and read from email
func (s *EmailReviewAppService) ownsAccounts(ctx context.Context, userID string, ids []uint64) error {
	accounts, err := s.repo.Accounts(ctx, userID)
	if err != nil {
		return err
	}
	readable := make(map[uint64]bool, len(accounts))
	for _, a := range accounts {
		readable[a.ID] = !a.Broken // a connection down cannot be read: the job would only fail
	}
	for _, id := range ids {
		if !readable[id] {
			return domain.ErrEmailReviewNothingRead
		}
	}
	return nil
}

// review loads a review of that person (a review of someone else is "not found")
func (s *EmailReviewAppService) review(ctx context.Context, userID string, id int64) (*domain.EmailReview, error) {
	review, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if review.UserID != userID {
		return nil, domain.ErrDataNotFound
	}
	return review, nil
}

// Detail: the review and, while it waits for a decision, its candidates
func (s *EmailReviewAppService) Detail(ctx context.Context, userID string, reviewID int64) (*domain.EmailReviewDetail, error) {
	review, err := s.review(ctx, userID, reviewID)
	if err != nil {
		return nil, err
	}
	detail := &domain.EmailReviewDetail{Review: *review, Items: []domain.EmailReviewItem{}}
	if !review.Open() {
		return detail, nil
	}
	if detail.Items, err = s.repo.Items(ctx, reviewID); err != nil {
		return nil, err
	}
	return detail, nil
}

// Apply creates the chosen candidates through the path of the email worker (idempotent by source_message_id,
// categories predicted, card payments linked) and discards the rest. One decision per review.
func (s *EmailReviewAppService) Apply(ctx context.Context, adminID, userID string, reviewID int64,
	req domain.EmailReviewApply) (*domain.EmailReviewResult, error) {
	review, err := s.review(ctx, userID, reviewID)
	if err != nil {
		return nil, err
	}
	if !review.Open() {
		return nil, domain.ErrEmailReviewClosed
	}
	items, err := s.repo.Items(ctx, review.ID)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]domain.EmailReviewItem, len(items))
	for _, item := range items {
		byID[item.ID] = item
	}
	chosen := make(domain.Transactions, 0, len(req.ItemIDs))
	seen := make(map[int64]bool, len(req.ItemIDs))
	for _, id := range req.ItemIDs {
		item, ok := byID[id]
		if !ok || seen[id] || item.AccountID == nil {
			return nil, domain.ErrEmailReviewItem
		}
		seen[id] = true
		chosen = append(chosen, item.Transaction(userID))
	}

	claimed, err := s.repo.Claim(ctx, review.ID, domain.EmailReviewApplying)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return nil, domain.ErrEmailReviewClosed
	}

	created, err := s.txs.AdminCreateTransactions(context.WithoutCancel(ctx), userID, chosen)
	if err != nil {
		if rErr := s.repo.Reopen(context.WithoutCancel(ctx), review.ID, err.Error()); rErr != nil {
			slog.Error("reopening email review", "review_id", review.ID, "error", rErr)
		}
		return nil, err
	}
	result := &domain.EmailReviewResult{Approved: len(chosen), Created: len(created.Created), Skipped: len(created.Skipped)}
	if err = s.repo.Close(context.WithoutCancel(ctx), review.ID, domain.EmailReviewApplied, result); err != nil {
		return nil, err
	}
	if err = s.audit.Audit(context.WithoutCancel(ctx), domain.AdminAudit{AdminID: adminID,
		Action: domain.AdminActionEmailReviewApply, Target: userID, Detail: map[string]any{
			"review_id": review.ID, "approved": result.Approved, "created": result.Created, "skipped": result.Skipped,
		}}); err != nil {
		// the transactions exist already: the missing audit row is logged, not hidden behind an error
		slog.Error("auditing email review apply", "review_id", review.ID, "error", err)
	}
	return result, nil
}

// Discard closes the review without creating anything and deletes its candidates
func (s *EmailReviewAppService) Discard(ctx context.Context, adminID, userID string, reviewID int64) error {
	review, err := s.review(ctx, userID, reviewID)
	if err != nil {
		return err
	}
	// a review that is still reading can be discarded too: its jobs finish into a closed review
	claimed, err := s.repo.Claim(ctx, review.ID, domain.EmailReviewDiscarded)
	if err != nil {
		return err
	}
	if !claimed {
		return domain.ErrEmailReviewClosed
	}
	if err = s.repo.Close(ctx, review.ID, domain.EmailReviewDiscarded, nil); err != nil {
		return err
	}
	return s.audit.Audit(ctx, domain.AdminAudit{AdminID: adminID, Action: domain.AdminActionEmailReviewDiscard,
		Target: userID, Detail: map[string]any{"review_id": review.ID}})
}
