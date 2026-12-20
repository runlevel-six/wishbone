# Enable single sign-on

Let people sign in to Wishbone through your OpenID Connect provider, using
[Authelia](https://www.authelia.com) as the worked example. Any provider that
supports the authorization code flow with PKCE works the same way.

Single sign-on here is something an **existing** account links to. Nobody
migrates, nobody gets a new account, and lists, claims and history stay where
they are. Passwords keep working for everyone, linked or not.

## 1. Register Wishbone with the provider

Wishbone is a confidential client: it has a client secret and exchanges the
code server-side. It asks for the scopes `openid profile` and always uses PKCE
with `S256`.

The redirect URI is `https://<your Wishbone host>/auth/oidc/callback`, unless
you set `WISHBONE_OIDC_REDIRECT_URL` to something else.

In Authelia's `configuration.yml`:

```yaml
identity_providers:
  oidc:
    clients:
      - client_id: 'wishbone'
        client_name: 'Wishbone'
        # Generate with: authelia crypto hash generate pbkdf2 --random
        # Authelia stores the digest; Wishbone gets the plain secret.
        client_secret: '$pbkdf2-sha512$310000$...'
        public: false
        authorization_policy: 'one_factor'
        require_pkce: true
        pkce_challenge_method: 'S256'
        redirect_uris:
          - 'https://wishes.example.com/auth/oidc/callback'
        scopes:
          - 'openid'
          - 'profile'
        grant_types:
          - 'authorization_code'
        response_types:
          - 'code'
        token_endpoint_auth_method: 'client_secret_basic'
```

Restart Authelia and check that
`https://auth.example.com/.well-known/openid-configuration` answers.

## 2. Configure Wishbone

```sh
WISHBONE_BASE_URL=https://wishes.example.com
WISHBONE_OIDC_ISSUER=https://auth.example.com
WISHBONE_OIDC_CLIENT_ID=wishbone
WISHBONE_OIDC_CLIENT_SECRET=<the plain secret>
WISHBONE_OIDC_NAME=Authelia            # optional: "Sign in with Authelia"
```

On Kubernetes, put the client secret in the Secret alongside
`WISHBONE_SECRET_KEY`, not in the Deployment. Every variable is described in
[Configuration](../reference/configuration.md#single-sign-on).

The issuer must be exactly what the discovery document says, trailing slash
included or not. It must be `https`; plain `http` is accepted only with
`WISHBONE_SECURE_COOKIES=false`, for local development. Wishbone refuses to
start with an issuer but no client ID, no client secret, or neither a redirect
URL nor a base URL.

Set `WISHBONE_SECRET_KEY` as well, if you have not: it signs the short-lived
cookie that carries a sign-in across the trip to the provider, so with a random
per-process key a restart in the middle of a sign-in makes that one attempt fail.

Wishbone contacts the provider only on the first single sign-on request, not at
startup. If the provider is down, Wishbone starts, password sign-in works, and
the single sign-on buttons answer "single sign-on is unavailable right now, sign
in with your password".

The provider is the operator's own, often on the LAN, so this traffic does not
go through the private-address guard that protects link lookup.

## 3. How a person links their account

1. Sign in with their Wishbone username and password, as always.
2. Open **Account** and press **Link** under "Sign in with Authelia".
3. Sign in at Authelia (if not already) and come back. The page says "Linked."

From then on, **Sign in with Authelia** on the sign-in page takes them straight
in. **Unlink** on the same account page removes the link; their password is not
affected by linking, unlinking or anything else here, and changing the password
does not remove the link.

An identity can be linked to only one account, and an account to only one
identity at this provider. Trying to link an identity someone else already
linked shows "That sign-in is already linked to another Wishbone account."

## What happens to identities nobody linked

Nothing. Signing in at the provider with an identity that is not linked shows
"That sign-in isn't linked to a Wishbone account yet. Sign in with your
password, then link it from your account page." No account is created and no
session starts. Invites remain the only way to get an account, so having a login
at your provider does not by itself get anyone into Wishbone.

## If you reset the provider

The link is keyed on the provider's **subject identifier** (the `sub` claim)
together with the issuer, never on a username or email address. Authelia derives
`sub` from its own user store; if that store is rebuilt, or you move to another
provider or issuer URL, every person's `sub` changes and their links stop
matching. Nothing is lost on the Wishbone side: people sign in with their
password, **Unlink**, and **Link** again.
