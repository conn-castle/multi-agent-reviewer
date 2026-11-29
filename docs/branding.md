# Project identity

The approved logo is the four-part charcoal/coral speech bubble with a filled
tail and bold code brackets (the selected C2 design).

`internal/branding/assets/logo.svg` is the canonical artwork. Its tight square
viewBox preserves roughly 1% padding at the widest edges without clipping the
strokes. Do not reconstruct the mark or add internal padding to favicon exports.

The management UI and GitHub onboarding pages use the embedded assets through
`internal/branding`, and `website/public/{logo.svg,favicon.ico,apple-touch-icon.png}`
share those canonical SVG, ICO, and Apple touch icon assets. The SVG favicon
adapts to the browser's color scheme; the dark-header version is derived from
the same SVG. The ICO supplies 16, 32, and 48px images, and the Apple touch icon
is 180px on white.

## GitHub App avatar

Upload `internal/branding/assets/github-app-logo.png` in the App's settings:
**Display information → Upload a logo → Set new avatar**. Use `#ffffff` for the
badge background and preserve the full image when cropping. The PNG is 200×200
and is also downloadable from the deployed management service at
`/assets/github-app-logo.png`, without signing in.

GitHub's [documented avatar flow](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/creating-a-custom-badge-for-your-github-app)
requires this upload after registration. The
[App manifest parameters](https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest#github-app-manifest-parameters)
do not include a logo. The browser installer offers a dedicated optional page
within Connect GitHub, after AWS saves the App credentials and before repository
selection. It provides the image and the exact App settings link, using GitHub’s
returned App slug. Settings open in another tab; Continue and Skip both lead
directly to repository selection in the installation tab. MAR does not claim to
verify the upload. Resuming from the installation status (`/setup`) reaches the
same page through its setup-authorized `/setup/icon` route; both `/setup/icon`
and the `/github/setup` callback continuation route share the
`internal/githubonboarding/icon.html` instructions, image, and settings link.
Updating this repository does not itself
change an existing GitHub App avatar; an owner or App manager must upload it.

## Regenerating raster assets

With the repository's globally installed `playwright-cli` and browser available:

```sh
node scripts/render-branding.mjs
```

This reads the canonical SVG and regenerates the checked-in ICO, Apple touch
icon, and GitHub App PNG in `internal/branding/assets/`. It runs locally, makes
no network requests, and uses a temporary directory under `os.tmpdir()`
(`mar-branding-render-*`), removing those browser artifacts when finished.
