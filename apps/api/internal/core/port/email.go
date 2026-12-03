package port

import (
	"cash-flow/internal/core/domain"
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

//go:generate mockgen -source=email.go -destination=mock/email.go -package=mock

type EmailAPI interface {
	GetAuthURL(provider string) (*string, error)
	GetToken(ctx context.Context, provider string, code string) (*domain.EmailToken, error)
	// ReadEmail enqueues one job per connection and sender; a window makes it the read of a review (000057)
	ReadEmail(accounts []domain.Account, window *domain.ReadWindow) *domain.ReadEmailResponse
}

type EmailRepository interface {
	RegisterEmail(ctx context.Context, email *domain.Email) error
	GetEmail(ctx context.Context, userID string, id uint64, isActive *bool) (*domain.Email, error)
	ListEmails(ctx context.Context, userID string, skip uint64, limit uint64) ([]domain.Email, error)
	UpdateEmail(ctx context.Context, email *domain.Email) error
	DeleteEmailTrx(ctx context.Context, tx pgx.Tx, userID string, id uint64) error
	SaveEmailError(ctx context.Context, emailID uint64, errorMsg string) error
	// ClaimConnectionAlert marks alert_sent_at when the connection has an error, the user wants these
	// alerts and none was sent in the cooldown (atomic). ok=false means "do not send".
	ClaimConnectionAlert(ctx context.Context, emailID uint64, cooldown time.Duration) (*domain.ConnectionAlert, bool, error)
}

type EmailService interface {
	GetUserAuthURL(ctx context.Context, userID, provider string, reconnectID *uint64) (*string, error)
	RegisterUserEmail(ctx context.Context, email *domain.Email) error
	GetUserEmailToken(ctx context.Context, userID string, id uint64) (*domain.Email, error)
	ListUserEmails(ctx context.Context, userID string, skip uint64, limit uint64) ([]domain.Email, error)
	UpdateUserEmail(ctx context.Context, email *domain.Email) error
	DeleteEmail(ctx context.Context, userID string, id uint64) error
	SaveEmailError(ctx context.Context, emailID uint64, errorMsg string) error
	ReadEmail(ctx context.Context, userID string, accountIDs []uint64) (*domain.ReadEmailResponse, error)
	// ReadEmailWindow is ReadEmail for a review: same accounts and groups, a range in UTC (000057)
	ReadEmailWindow(ctx context.Context, userID string, accountIDs []uint64, window *domain.ReadWindow) (*domain.ReadEmailResponse, error)
}
