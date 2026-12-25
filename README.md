<p align="center">
  <img src="docs/assets/wordmark.png" alt="Wishbone — private wishlists, shared joy" width="620">
</p>

A self-hosted wishlist app for a small, closed group of people who buy each
other presents. Everyone has an account; nothing is public.

## What it does

- Invite-only accounts, server-side sessions, argon2id passwords.
- Lists that are private, shared with everyone, or shared with named people.
- Items with quantity, notes, pictures, prices and per-category details.
- Claiming, partial claiming, releasing, and marking things bought.
- Read any list by price, when things were added, or category — and move an item
  from one of your lists to another, claims and all.
- **Owner-blindness**: a list owner learns nothing about claims on their own
  items — not hidden in the interface, absent from the data the page is built
  from.
- Each person picks the color the app wears — three palettes, light and dark.
- Optional link lookup: paste a product URL and Wishbone reads the page itself,
  through a fetcher hardened against SSRF, and never hotlinks the picture.
- Optional barcode scanner: scan or type the number on a packet to prefill the
  add-item form. The camera picture stays on the device; the number goes to
  UPCitemdb. Off unless `WISHBONE_BARCODE_ENABLED` is set.
- Optional single sign-on (OpenID Connect, e.g. Authelia) that existing
  accounts link to; passwords keep working. Off unless `WISHBONE_OIDC_ISSUER` is
  set, with `WISHBONE_OIDC_CLIENT_ID`, `WISHBONE_OIDC_CLIENT_SECRET` and
  optionally `WISHBONE_OIDC_REDIRECT_URL` and `WISHBONE_OIDC_NAME`. See
  [Enable single sign-on](docs/how-to/enable-single-sign-on.md).

## Try it in ten minutes

```sh
make tools
WISHBONE_DEV_PASSWORD=localdevpassword make run
```

Then follow [Your first list and first
claim](docs/tutorials/first-list-and-first-claim.md), which walks through
building a list, claiming from it as a second person, and watching the owner's
page stay identical.

## Documentation

Full documentation is in [`docs/`](docs/README.md), organised as
[Diátaxis](https://diataxis.fr):

- **[Tutorials](docs/tutorials/first-list-and-first-claim.md)** — learn the app
  by using it
- **How-to guides** — [run locally](docs/how-to/run-locally.md),
  [deploy](docs/how-to/deploy.md), [invite people](docs/how-to/invite-people.md),
  [sort and move things](docs/how-to/organize-a-list.md),
  [choose a color](docs/how-to/choose-your-color.md),
  [back up](docs/how-to/back-up-and-restore.md),
  [enable link lookup](docs/how-to/enable-link-lookup.md),
  [work on the code](docs/how-to/develop.md)
- **Reference** — [configuration](docs/reference/configuration.md),
  [routes](docs/reference/routes.md),
  [data model](docs/reference/data-model.md),
  [extraction](docs/reference/extraction.md)
- **Explanation** — [owner-blindness](docs/explanation/owner-blindness.md),
  [outbound fetching](docs/explanation/outbound-fetching.md),
  [storage and concurrency](docs/explanation/storage-and-concurrency.md),
  [extraction trade-offs](docs/explanation/extraction-trade-offs.md)

## Built with

Go, `chi`, [templ](https://templ.guide) and htmx, over SQLite via a pure-Go
driver. No npm, no build step for the frontend, no framework. The result is a
single static binary in a `scratch` container.

## Status

Implemented: foundation, claims, extraction, categories — the full must-ship
scope and then some.

Not implemented yet:

- An importer for data from a previous wishlist app. The schema was written
  first, deliberately, so the old data model could not shape it; the columns it
  will need already exist.
- An optional local-LLM extraction tier.

A link-health job re-checks saved links on a schedule. The extraction sidecar
is built, licensed ([MIT](NOTICE)) and deployed by default; delete its patch
from the kustomization to run without it.

## On a phone

Installs to the home screen on both platforms. Sharing a link into it works
natively on Android; iPhone needs a one-time Shortcut, since iOS Safari has no
web share target. Either way the link lands on an add-item form with the lookup
already running. See [Add items from your phone](docs/how-to/add-from-your-phone.md).

For something with no link at all, the item form's **Take a photo** opens the
camera. A large photo is made smaller on the phone before it is sent, and
stored the right way up.

Nothing authenticated is cached offline — deliberately. See the service worker
for why.

## Development

```sh
make check    # gofmt, vet, tests
make race     # claim concurrency under the race detector
```

See [Work on the code](docs/how-to/develop.md).

## License

Apache 2.0. See [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE).
