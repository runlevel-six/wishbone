package store

import (
	"context"
	"database/sql"
	"errors"

	"wishbone/internal/model"
)

// LinkIdentity ties the provider identity (issuer, subject) to an existing
// account. It returns model.ErrConflict when that identity is already linked to
// anyone, or when the account already has a link at this issuer.
func (s *Store) LinkIdentity(ctx context.Context, issuer, subject, userID string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO user_identities (issuer, subject, user_id, created_at) VALUES (?,?,?,?)`,
		issuer, subject, userID, model.TimeString(model.Now()))
	if isUniqueViolation(err) {
		return model.ErrConflict
	}
	return err
}

// UserByIdentity returns the account linked to (issuer, subject), or
// model.ErrNotFound.
func (s *Store) UserByIdentity(ctx context.Context, issuer, subject string) (*model.User, error) {
	return scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userCols+` FROM users
		  WHERE id = (SELECT user_id FROM user_identities WHERE issuer = ? AND subject = ?)`,
		issuer, subject))
}

// IdentityForUser returns the subject this account is linked to at issuer, or
// model.ErrNotFound when it has no link there.
func (s *Store) IdentityForUser(ctx context.Context, userID, issuer string) (string, error) {
	var subject string
	err := s.db.QueryRowContext(ctx,
		`SELECT subject FROM user_identities WHERE user_id = ? AND issuer = ?`,
		userID, issuer).Scan(&subject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", model.ErrNotFound
	}
	return subject, err
}

// UnlinkIdentity removes this account's link at issuer. Removing a link that
// does not exist is not an error.
func (s *Store) UnlinkIdentity(ctx context.Context, userID, issuer string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM user_identities WHERE user_id = ? AND issuer = ?`, userID, issuer)
	return err
}
