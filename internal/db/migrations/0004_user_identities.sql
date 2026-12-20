-- Single sign-on links (OpenID Connect). One row ties an existing account to
-- one identity at one provider, keyed on the provider's issuer and its stable
-- subject identifier: never a username or an email address, which a provider
-- may let people change.
--
-- A table of its own rather than columns on users: a person has at most one
-- link per issuer, most people have none, and userCols/insertUser stay as they
-- are. Deleting an account removes its links.
CREATE TABLE user_identities (
  issuer     TEXT NOT NULL,
  subject    TEXT NOT NULL,
  user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at TEXT NOT NULL,
  PRIMARY KEY (issuer, subject),
  UNIQUE (user_id, issuer)
) STRICT;
