# Authentication

- `gh auth status` prints the active host(s), user, and which env var (if
  any) is being honored.
- `gh auth status --json` is supported.
- Stored credentials may be expiring tokens that `gh` refreshes automatically.
  `gh auth status --json hosts` reports these with `"refreshable": true` and a
  `tokenExpiresAt` timestamp.
- Expiring tokens are not available on every host. So far only github.com
  and GHE.com (`*.ghe.com`) hosts support them; other hosts keep using
  regular tokens.
- Do not cache the output of `gh auth token`: an expiring token can stop
  working at any time because `gh` rotates it on refresh. Run `gh auth token`
  again each time you need one, or prefer `gh api` over raw HTTP calls so `gh`
  handles the refresh for you.
- Any `gh` command that needs a token may first refresh an expiring one,
  which can take several seconds on a slow network. Do not kill `gh` after a
  short timeout: if it is stopped in the middle of a refresh, the old refresh
  token is already spent and the new one is never saved, so the user has to
  sign in again. A timeout of a few seconds is not enough. When running `gh`
  from code or scripts, prefer no hard kill, or a generous one. If you can't
  wait, stop waiting for the result but let `gh` keep running instead of
  killing it.
- The same applies to Git commands that reach GitHub (such as `git fetch`,
  `git pull`, `git push` or `git clone`) when `gh` is the Git credential
  helper, as set up by `gh auth setup-git` or `gh auth login`. Git runs
  `gh auth git-credential`, which may refresh the token, so killing Git
  (or its process group) after a short timeout can lose the credential too.
- A `refresh_expired` state in `gh auth status --json hosts` means the refresh
  token was rejected. Recovery needs an interactive `gh auth login` or
  `gh auth refresh`, so ask the user to run it instead of retrying.
- Tokens from `GH_TOKEN` or `GITHUB_TOKEN` are used as is and never refreshed.
