package service

import (
	"cash-flow/internal/core/domain"
	"cash-flow/internal/core/port/mock"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeWindowReader struct {
	calls  []*domain.ReadWindow
	ids    [][]uint64
	reads  []domain.Read
	failed error
}

func (f *fakeWindowReader) ReadEmailWindow(_ context.Context, _ string, ids []uint64, w *domain.ReadWindow) (*domain.ReadEmailResponse, error) {
	f.calls = append(f.calls, w)
	f.ids = append(f.ids, ids)
	if f.failed != nil {
		return nil, f.failed
	}
	return &domain.ReadEmailResponse{Reads: f.reads}, nil
}

type fakeCreator struct {
	userID string
	txs    domain.Transactions
	result *domain.AdminCreateResult
	err    error
}

func (f *fakeCreator) AdminCreateTransactions(_ context.Context, userID string, txs domain.Transactions) (*domain.AdminCreateResult, error) {
	f.userID, f.txs = userID, txs
	return f.result, f.err
}

func newEmailReviewService(t *testing.T) (*EmailReviewAppService, *mock.MockEmailReviewRepository, *mock.MockAdminService, *fakeWindowReader, *fakeCreator) {
	ctrl := gomock.NewController(t)
	repo := mock.NewMockEmailReviewRepository(ctrl)
	audit := mock.NewMockAdminService(ctrl)
	reader := &fakeWindowReader{}
	creator := &fakeCreator{}
	return NewEmailReviewService(repo, reader, creator, audit), repo, audit, reader, creator
}

func jobID(s string) *string { return &s }

var reviewAccounts = []domain.EmailReviewAccount{{ID: 11, Name: "Ahorros"}, {ID: 12, Name: "Visa"}, {ID: 13, Name: "Caída", Broken: true}}

func validReview() domain.EmailReviewRequest {
	return domain.EmailReviewRequest{AccountIDs: []uint64{11, 12}, From: "2026-11-01", To: "2026-11-15",
		ConsentNote: "  Lo pidió por WhatsApp el 1-dic  "}
}

func TestEmailReview_Create(t *testing.T) {
	ctx := context.Background()
	since := time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC)
	until := time.Date(2026, 11, 16, 5, 0, 0, 0, time.UTC)

	t.Run("enqueues the window in the person's zone and counts the jobs", func(t *testing.T) {
		svc, repo, audit, reader, _ := newEmailReviewService(t)
		reader.reads = []domain.Read{{MessageID: jobID("5")}, {MessageID: jobID("6")}, {Error: "boom"}}
		repo.EXPECT().Today(gomock.Any(), "u1").Return("2026-12-02", "America/Bogota", nil)
		repo.EXPECT().Accounts(gomock.Any(), "u1").Return(reviewAccounts, nil)
		repo.EXPECT().Bounds(gomock.Any(), "u1", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)).Return(&domain.DayBounds{Since: since, Until: until}, nil)
		repo.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r *domain.EmailReview) error {
			assert.Equal(t, "Lo pidió por WhatsApp el 1-dic", r.ConsentNote, "the note is trimmed")
			assert.Equal(t, "a1", r.AdminID)
			assert.Equal(t, since, r.Since)
			assert.Equal(t, until, r.Until)
			r.ID = 9
			return nil
		})
		audit.EXPECT().Audit(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, a domain.AdminAudit) error {
			assert.Equal(t, domain.AdminActionEmailReviewCreate, a.Action)
			assert.Equal(t, "u1", a.Target)
			assert.Equal(t, int64(9), a.Detail["review_id"])
			assert.NotContains(t, a.Detail, "consent_note")
			return nil
		})
		repo.EXPECT().SetJobs(gomock.Any(), int64(9), 2).Return(nil)
		repo.EXPECT().Get(gomock.Any(), int64(9)).Return(&domain.EmailReview{ID: 9, Status: domain.EmailReviewReading}, nil)

		review, err := svc.Create(ctx, "a1", "u1", validReview())
		require.NoError(t, err)
		assert.Equal(t, int64(9), review.ID)
		require.Len(t, reader.calls, 1)
		assert.Equal(t, &domain.ReadWindow{ReviewID: 9, Since: since, Until: until}, reader.calls[0])
		assert.Equal(t, []uint64{11, 12}, reader.ids[0])
	})

	t.Run("rejects a range in the future, too long or without consent before touching anything", func(t *testing.T) {
		for name, mutate := range map[string]func(*domain.EmailReviewRequest){
			"future":     func(r *domain.EmailReviewRequest) { r.To = "2026-12-03" },
			"reversed":   func(r *domain.EmailReviewRequest) { r.From, r.To = "2026-11-15", "2026-11-01" },
			"too long":   func(r *domain.EmailReviewRequest) { r.From = "2026-08-01" },
			"bad day":    func(r *domain.EmailReviewRequest) { r.From = "1-nov" },
			"no consent": func(r *domain.EmailReviewRequest) { r.ConsentNote = "   " },
		} {
			t.Run(name, func(t *testing.T) {
				svc, repo, _, reader, _ := newEmailReviewService(t)
				repo.EXPECT().Today(gomock.Any(), "u1").Return("2026-12-02", "America/Bogota", nil)
				req := validReview()
				mutate(&req)
				_, err := svc.Create(ctx, "a1", "u1", req)
				assert.Error(t, err)
				assert.Empty(t, reader.calls)
			})
		}
	})

	t.Run("an account of someone else or with its connection down is refused", func(t *testing.T) {
		for _, ids := range [][]uint64{{11, 99}, {13}} {
			svc, repo, _, reader, _ := newEmailReviewService(t)
			repo.EXPECT().Today(gomock.Any(), "u1").Return("2026-12-02", "America/Bogota", nil)
			repo.EXPECT().Accounts(gomock.Any(), "u1").Return(reviewAccounts, nil)
			req := validReview()
			req.AccountIDs = ids
			_, err := svc.Create(ctx, "a1", "u1", req)
			assert.ErrorIs(t, err, domain.ErrEmailReviewNothingRead)
			assert.Empty(t, reader.calls)
		}
	})

	t.Run("nothing enqueued leaves the review failed", func(t *testing.T) {
		svc, repo, audit, reader, _ := newEmailReviewService(t)
		reader.reads = []domain.Read{{Error: "boom"}}
		repo.EXPECT().Today(gomock.Any(), "u1").Return("2026-12-02", "America/Bogota", nil)
		repo.EXPECT().Accounts(gomock.Any(), "u1").Return(reviewAccounts, nil)
		repo.EXPECT().Bounds(gomock.Any(), "u1", gomock.Any(), gomock.Any()).Return(&domain.DayBounds{Since: since, Until: until}, nil)
		repo.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r *domain.EmailReview) error { r.ID = 9; return nil })
		audit.EXPECT().Audit(gomock.Any(), gomock.Any()).Return(nil)
		repo.EXPECT().Fail(gomock.Any(), int64(9), gomock.Any()).Return(nil)

		_, err := svc.Create(ctx, "a1", "u1", validReview())
		assert.ErrorIs(t, err, domain.ErrEmailReviewNothingRead)
	})
}

func reviewItems() []domain.EmailReviewItem {
	acc := uint64(11)
	hint := "1234"
	return []domain.EmailReviewItem{
		{ID: 1, AccountID: &acc, Description: "COMPRA EN ÉXITO", Expense: true, Amount: decimal.RequireFromString("50000.5"),
			Date: time.Date(2026, 11, 3, 14, 0, 0, 0, time.UTC), SourceMessageID: "m1", SourceAccountHint: &hint, State: domain.EmailReviewItemNew},
		{ID: 2, AccountID: &acc, Description: "pago tarjeta", Amount: decimal.RequireFromString("100"), CardPayment: true,
			ShouldVerify: true, Date: time.Date(2026, 11, 4, 14, 0, 0, 0, time.UTC), SourceMessageID: "m2", State: domain.EmailReviewItemNew},
		{ID: 3, Description: "sin cuenta", Amount: decimal.RequireFromString("1"), SourceMessageID: "m3", State: domain.EmailReviewItemNoAccount},
	}
}

func TestEmailReview_Apply(t *testing.T) {
	ctx := context.Background()
	ready := &domain.EmailReview{ID: 9, UserID: "u1", Status: domain.EmailReviewReady}

	t.Run("creates the chosen ones through the worker's path and closes the review", func(t *testing.T) {
		svc, repo, audit, _, creator := newEmailReviewService(t)
		creator.result = &domain.AdminCreateResult{Created: []domain.Transaction{{ID: 70}}, Skipped: []domain.SkippedTransaction{{}}}
		repo.EXPECT().Get(gomock.Any(), int64(9)).Return(ready, nil)
		repo.EXPECT().Items(gomock.Any(), int64(9)).Return(reviewItems(), nil)
		repo.EXPECT().Claim(gomock.Any(), int64(9), domain.EmailReviewApplying).Return(true, nil)
		repo.EXPECT().Close(gomock.Any(), int64(9), domain.EmailReviewApplied,
			&domain.EmailReviewResult{Approved: 2, Created: 1, Skipped: 1}).Return(nil)
		audit.EXPECT().Audit(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, a domain.AdminAudit) error {
			assert.Equal(t, domain.AdminActionEmailReviewApply, a.Action)
			return nil
		})

		result, err := svc.Apply(ctx, "a1", "u1", 9, domain.EmailReviewApply{ItemIDs: []int64{1, 2}})
		require.NoError(t, err)
		assert.Equal(t, 1, result.Created)

		assert.Equal(t, "u1", creator.userID)
		require.Len(t, creator.txs, 2)
		first := creator.txs[0]
		assert.Equal(t, "Compra en éxito", first.Description)
		assert.Equal(t, 50000.5, first.Amount)
		assert.True(t, first.Automated)
		assert.Equal(t, uint64(11), first.Account.ID)
		assert.Equal(t, "m1", *first.SourceMessageID)
		assert.Equal(t, "1234", *first.SourceAccountHint)
		assert.True(t, creator.txs[1].NeedsCounterpart, "a card payment waits for its other leg")
		assert.True(t, creator.txs[1].ShouldVerify)
	})

	t.Run("an item without account, repeated or from elsewhere is refused before claiming", func(t *testing.T) {
		for _, ids := range [][]int64{{3}, {1, 1}, {404}} {
			svc, repo, _, _, creator := newEmailReviewService(t)
			repo.EXPECT().Get(gomock.Any(), int64(9)).Return(ready, nil)
			repo.EXPECT().Items(gomock.Any(), int64(9)).Return(reviewItems(), nil)
			_, err := svc.Apply(ctx, "a1", "u1", 9, domain.EmailReviewApply{ItemIDs: ids})
			assert.ErrorIs(t, err, domain.ErrEmailReviewItem)
			assert.Nil(t, creator.txs)
		}
	})

	t.Run("a review of another person is not found", func(t *testing.T) {
		svc, repo, _, _, _ := newEmailReviewService(t)
		repo.EXPECT().Get(gomock.Any(), int64(9)).Return(ready, nil)
		_, err := svc.Apply(ctx, "a1", "u2", 9, domain.EmailReviewApply{ItemIDs: []int64{1}})
		assert.ErrorIs(t, err, domain.ErrDataNotFound)
	})

	t.Run("one decision per review", func(t *testing.T) {
		svc, repo, _, _, creator := newEmailReviewService(t)
		repo.EXPECT().Get(gomock.Any(), int64(9)).Return(ready, nil)
		repo.EXPECT().Items(gomock.Any(), int64(9)).Return(reviewItems(), nil)
		repo.EXPECT().Claim(gomock.Any(), int64(9), domain.EmailReviewApplying).Return(false, nil)
		_, err := svc.Apply(ctx, "a1", "u1", 9, domain.EmailReviewApply{ItemIDs: []int64{1}})
		assert.ErrorIs(t, err, domain.ErrEmailReviewClosed)
		assert.Nil(t, creator.txs)

		svc, repo, _, _, _ = newEmailReviewService(t)
		repo.EXPECT().Get(gomock.Any(), int64(9)).Return(&domain.EmailReview{ID: 9, UserID: "u1", Status: domain.EmailReviewApplied}, nil)
		_, err = svc.Apply(ctx, "a1", "u1", 9, domain.EmailReviewApply{ItemIDs: []int64{1}})
		assert.ErrorIs(t, err, domain.ErrEmailReviewClosed)
	})

	t.Run("a failed creation reopens the review", func(t *testing.T) {
		svc, repo, _, _, creator := newEmailReviewService(t)
		creator.err = errors.New("db down")
		repo.EXPECT().Get(gomock.Any(), int64(9)).Return(ready, nil)
		repo.EXPECT().Items(gomock.Any(), int64(9)).Return(reviewItems(), nil)
		repo.EXPECT().Claim(gomock.Any(), int64(9), domain.EmailReviewApplying).Return(true, nil)
		repo.EXPECT().Reopen(gomock.Any(), int64(9), "db down").Return(nil)
		_, err := svc.Apply(ctx, "a1", "u1", 9, domain.EmailReviewApply{ItemIDs: []int64{1}})
		assert.EqualError(t, err, "db down")
	})
}

func TestEmailReview_DetailAndDiscard(t *testing.T) {
	ctx := context.Background()

	t.Run("items only while the review is open", func(t *testing.T) {
		svc, repo, _, _, _ := newEmailReviewService(t)
		repo.EXPECT().Get(gomock.Any(), int64(9)).Return(&domain.EmailReview{ID: 9, UserID: "u1", Status: domain.EmailReviewReading}, nil)
		detail, err := svc.Detail(ctx, "u1", 9)
		require.NoError(t, err)
		assert.Empty(t, detail.Items)

		repo.EXPECT().Get(gomock.Any(), int64(9)).Return(&domain.EmailReview{ID: 9, UserID: "u1", Status: domain.EmailReviewReady}, nil)
		repo.EXPECT().Items(gomock.Any(), int64(9)).Return(reviewItems(), nil)
		detail, err = svc.Detail(ctx, "u1", 9)
		require.NoError(t, err)
		assert.Len(t, detail.Items, 3)
	})

	t.Run("discard closes, deletes the candidates and audits", func(t *testing.T) {
		svc, repo, audit, _, _ := newEmailReviewService(t)
		repo.EXPECT().Get(gomock.Any(), int64(9)).Return(&domain.EmailReview{ID: 9, UserID: "u1", Status: domain.EmailReviewReading}, nil)
		repo.EXPECT().Claim(gomock.Any(), int64(9), domain.EmailReviewDiscarded).Return(true, nil)
		repo.EXPECT().Close(gomock.Any(), int64(9), domain.EmailReviewDiscarded, nil).Return(nil)
		audit.EXPECT().Audit(gomock.Any(), domain.AdminAudit{AdminID: "a1", Action: domain.AdminActionEmailReviewDiscard,
			Target: "u1", Detail: map[string]any{"review_id": int64(9)}}).Return(nil)
		require.NoError(t, svc.Discard(ctx, "a1", "u1", 9))
	})
}

func TestReadWindow_JobPayload(t *testing.T) {
	bogota, _ := time.LoadLocation("America/Bogota")
	request := domain.ReadEmailBodyRequest{EmailID: 7, SenderEmail: "a@banco.co", Onboarding: true}
	assert.Equal(t, "7:a@banco.co", request.DedupeKey())

	(&domain.ReadWindow{ReviewID: 9, Since: time.Date(2026, 11, 1, 0, 0, 0, 0, bogota),
		Until: time.Date(2026, 11, 16, 0, 0, 0, 0, bogota), Reprocess: true}).Apply(&request)

	assert.Equal(t, "7:a@banco.co:review:9", request.DedupeKey(), "a review never replaces the regular job")
	assert.False(t, request.Onboarding)
	assert.Equal(t, time.UTC, request.Since.Location())
	assert.Equal(t, time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC), *request.Since)
	assert.True(t, request.Reprocess)

	var none *domain.ReadWindow
	plain := domain.ReadEmailBodyRequest{EmailID: 7, SenderEmail: "a@banco.co"}
	none.Apply(&plain)
	assert.Nil(t, plain.Since)
}
