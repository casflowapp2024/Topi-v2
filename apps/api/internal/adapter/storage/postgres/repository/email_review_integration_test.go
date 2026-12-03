//go:build integration

package repository_test

import (
	"cash-flow/internal/adapter/storage/postgres/repository"
	"cash-flow/internal/core/domain"
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Migration 000057: manual reads of the admin panel. Days in the person's zone, accounts read from email, the
// state of each candidate, one decision per review and the candidates deleted when it is closed.
func TestEmailReviewRepository_Integration(t *testing.T) {
	ctx := context.Background()
	db := integrationDB(t)
	users := repository.NewUserRepository(db)
	repo := repository.NewEmailReviewRepository(db)

	userID := uuid.NewString()
	require.NoError(t, users.CreateUser(ctx, &domain.User{ID: userID, Email: "er-" + userID[:8] + "@example.com", Role: domain.RoleUser}))
	t.Cleanup(func() {
		_, _ = db.Exec(ctx, "DELETE FROM email_reviews WHERE user_id = $1", userID)
		for _, table := range []string{"transactions", "accounts", "categories", "banks", "emails", "user_extra"} {
			_, _ = db.Exec(ctx, "DELETE FROM "+table+" WHERE user_id = $1", userID)
		}
		_, _ = db.Exec(ctx, "DELETE FROM users WHERE id = $1", userID)
	})
	id := func(sql string, args ...any) uint64 {
		t.Helper()
		var out uint64
		require.NoError(t, db.QueryRow(ctx, sql, args...).Scan(&out))
		return out
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := db.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}

	// without user_extra the zone is UTC; with it, the person's
	_, zone, err := repo.Today(ctx, userID)
	require.NoError(t, err)
	assert.Equal(t, "UTC", zone)
	_, _, err = repo.Today(ctx, "nobody-"+userID)
	assert.ErrorIs(t, err, domain.ErrDataNotFound)

	exec("INSERT INTO user_extra (user_id, utc_offset, whatsapp) VALUES ($1, 'America/Bogota', '')", userID)
	bounds, err := repo.Bounds(ctx, userID, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	assert.True(t, bounds.Since.Equal(time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC)), "1-nov 00:00 in Bogotá: %s", bounds.Since)
	assert.True(t, bounds.Until.Equal(time.Date(2026, 11, 16, 5, 0, 0, 0, time.UTC)), "end of 15-nov in Bogotá: %s", bounds.Until)
	assert.Equal(t, "America/Bogota", bounds.Zone)

	// accounts: one healthy connection, one down; an account without connection is not listed
	healthy := id(`INSERT INTO emails (user_id, email, access_token, refresh_token, token_type, provider)
VALUES ($1, 'juan@gmail.com', 'a', 'r', 'Bearer', 'gmail') RETURNING id`, userID)
	down := id(`INSERT INTO emails (user_id, email, access_token, refresh_token, token_type, provider, error)
VALUES ($1, 'otra@gmail.com', 'a', 'r', 'Bearer', 'gmail', 'token_expired_or_revoked') RETURNING id`, userID)
	bank := id("INSERT INTO banks (user_id, name, email) VALUES ($1, 'Bancolombia', 'alertas@banco.test') RETURNING id", userID)
	account := func(name, digits string, email any) uint64 {
		return id(`INSERT INTO accounts (user_id, name, last_four_digits, bank_id, type_id, initial_balance, currency, email_id)
VALUES ($1, $2, $3, $4, 1, 0, 'COP', $5) RETURNING id`, userID, name, digits, bank, email)
	}
	ahorros := account("Ahorros", "1111", healthy)
	account("Caída", "2222", down)
	account("Manual", "3333", nil)

	accounts, err := repo.Accounts(ctx, userID)
	require.NoError(t, err)
	require.Len(t, accounts, 2)
	byName := map[string]domain.EmailReviewAccount{}
	for _, a := range accounts {
		byName[a.Name] = a
	}
	assert.Equal(t, "j***@gmail.com", byName["Ahorros"].Connection, "the address is masked")
	assert.False(t, byName["Ahorros"].Broken)
	assert.True(t, byName["Caída"].Broken)

	// a review: the worker finishes a job before the API knows how many it enqueued
	review := &domain.EmailReview{UserID: userID, AdminID: "admin-1", From: "2026-11-01", To: "2026-11-15",
		Since: bounds.Since, Until: bounds.Until, ConsentNote: "soporte", Status: domain.EmailReviewReading}
	require.NoError(t, repo.Create(ctx, review))
	exec(`UPDATE email_reviews SET jobs_done = 1, listed = 3 WHERE id = $1`, review.ID)
	require.NoError(t, repo.SetJobs(ctx, review.ID, 1))
	got, err := repo.Get(ctx, review.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.EmailReviewReady, got.Status, "SetJobs closes a review whose jobs already finished")
	assert.Equal(t, "2026-11-01", got.From)
	assert.Equal(t, 3, got.Listed)

	// candidates: one new, one the person already has, one without account, one of an account of someone else
	category := id("INSERT INTO categories (user_id, name, budget, emoji) VALUES ($1, 'Gasto ER', 0, '') RETURNING id", userID)
	exec(`INSERT INTO transactions (user_id, category_id, account_id, description, expense, amount, date, automated, currency, source_message_id)
VALUES ($1, $2, $3, 'ya está', true, 10, now(), true, 'COP', 'm-old')`, userID, category, ahorros)
	exec(`INSERT INTO email_review_items (review_id, job_key, account_id, description, expense, amount, date, source_message_id)
VALUES ($1, 'k', $2, 'nueva', true, 50000.5, '2026-11-03 14:00Z', 'm-new'),
       ($1, 'k', $2, 'ya está', true, 10, '2026-11-02 14:00Z', 'm-old'),
       ($1, 'k', NULL, 'sin cuenta', true, 1, '2026-11-04 14:00Z', 'm-none'),
       ($1, 'k', 999999999, 'ajena', true, 1, '2026-11-05 14:00Z', 'm-other')`, review.ID, ahorros)

	items, err := repo.Items(ctx, review.ID)
	require.NoError(t, err)
	require.Len(t, items, 4)
	states := map[string]string{}
	for _, it := range items {
		states[it.SourceMessageID] = it.State
	}
	assert.Equal(t, map[string]string{"m-old": "exists", "m-new": "new", "m-none": "no_account", "m-other": "no_account"}, states)
	assert.Equal(t, "m-old", items[0].SourceMessageID, "by date")
	assert.True(t, items[1].Amount.Equal(decimal.RequireFromString("50000.5")))
	assert.Equal(t, "Ahorros", items[1].AccountName)
	assert.Equal(t, "COP", items[1].Currency)

	// one decision: applying only from ready
	ok, err := repo.Claim(ctx, review.ID, domain.EmailReviewApplying)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = repo.Claim(ctx, review.ID, domain.EmailReviewApplying)
	require.NoError(t, err)
	assert.False(t, ok)
	ok, err = repo.Claim(ctx, review.ID, domain.EmailReviewDiscarded)
	require.NoError(t, err)
	assert.False(t, ok, "an applying review cannot be discarded")

	require.NoError(t, repo.Reopen(ctx, review.ID, "db down"))
	got, err = repo.Get(ctx, review.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.EmailReviewReady, got.Status)
	require.NotNil(t, got.LastError)

	require.NoError(t, repo.Close(ctx, review.ID, domain.EmailReviewApplied, &domain.EmailReviewResult{Approved: 2, Created: 1, Skipped: 1}))
	got, err = repo.Get(ctx, review.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.EmailReviewApplied, got.Status)
	assert.Equal(t, 1, *got.Created)
	assert.NotNil(t, got.DecidedAt)
	items, err = repo.Items(ctx, review.ID)
	require.NoError(t, err)
	assert.Empty(t, items, "only the counts stay")

	// a review still reading can be discarded; a failed start stays failed
	second := &domain.EmailReview{UserID: userID, AdminID: "admin-1", From: "2026-10-01", To: "2026-10-02",
		Since: bounds.Since, Until: bounds.Until, ConsentNote: "soporte", Status: domain.EmailReviewReading}
	require.NoError(t, repo.Create(ctx, second))
	ok, err = repo.Claim(ctx, second.ID, domain.EmailReviewDiscarded)
	require.NoError(t, err)
	assert.True(t, ok)

	third := &domain.EmailReview{UserID: userID, AdminID: "admin-1", From: "2026-10-01", To: "2026-10-02",
		Since: bounds.Since, Until: bounds.Until, ConsentNote: "soporte", Status: domain.EmailReviewReading}
	require.NoError(t, repo.Create(ctx, third))
	require.NoError(t, repo.Fail(ctx, third.ID, "nada"))

	list, err := repo.List(ctx, userID, 10)
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, third.ID, list[0].ID, "newest first")
	assert.Equal(t, domain.EmailReviewFailed, list[0].Status)
}
