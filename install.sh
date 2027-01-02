#!/bin/sh
# Uffici companion installer.
#
# One line on the machine that runs your harness — the portal gives it to you,
# with a pairing code in it:
#
#   curl -fsSL https://raw.githubusercontent.com/uffici-ai/uffici-companion/main/install.sh \
#     | sh -s -- --harness hermes --gateway-url https://agents.uffici.ai --pairing-code XXXX-XXXX
#
# The code can ride in the environment instead, out of the process list (an
# argument is readable there by every user on the machine):
#
#   curl -fsSL https://raw.githubusercontent.com/uffici-ai/uffici-companion/main/install.sh \
#     | UFFICI_PAIRING_CODE=XXXX-XXXX sh -s -- --harness hermes --gateway-url https://agents.uffici.ai
#
# A harness whose plugin is its own program names it with `--plugin` beside
# `--harness` (the portal's line carries both); the script passes both to
# `uffici setup` and prints them as they are — they name a plugin, never a secret:
#
#   curl -fsSL https://raw.githubusercontent.com/uffici-ai/uffici-companion/main/install.sh \
#     | UFFICI_PAIRING_CODE=XXXX-XXXX sh -s -- --plugin <plugin> --harness <kind> --gateway-url https://agents.uffici.ai
#
# This script does exactly one thing itself: it fetches the companion binary for
# this machine — the latest stable release, or the version you name — checks
# the release's signature (with cosign, when it is on the PATH) and the archive
# against the release's checksum list, and puts it on your PATH. Everything else — the service, the
# pairing, your harness's plugin, the doctor — is `uffici setup`, which this
# script hands every argument to. `uffici setup` says what it is about to do
# before each step; `--dry-run` makes it only say, and then this script installs
# nothing either. `--verbose` makes both say more while they work: this script
# each download's address and size, `uffici setup` how long every step took.
#
# Environment:
#   UFFICI_PAIRING_CODE     the pairing code from the portal (XXXX-XXXX), handed to `uffici setup`;
#                           `--pairing-code` still works, but puts the code in the process list
#   UFFICI_INSTALL_PREFIX   where the binary goes (default ~/.local; the binary is <prefix>/bin/uffici)
#   UFFICI_VERSION          install this release by name, a development build included (default: the
#                           latest stable release; what the agents gateway runs is told, never installed)
#   UFFICI_GATEWAY_URL      the agents gateway, if not given as --gateway-url (default: the one a
#                           previous setup recorded, else https://agents.uffici.ai)
#   UFFICI_GITHUB_TOKEN     a GitHub token, only for a release in a private repository
#   UFFICI_COMPANION_REPO, UFFICI_RELEASES_BASE_URL, UFFICI_RELEASES_API_URL
#                           where releases are fetched from (default uffici-ai/uffici-companion on
#                           https://github.com and https://api.github.com); https only. 🔴 They move
#                           the download, never the signer: the release must still be signed by
#                           Uffici's release workflow.
#   UFFICI_DEV_RELEASE_IDENTITY
#                           DEVELOPMENT ONLY: a regular expression that replaces the signer the
#                           release must carry (a fork's release workflow). Loud on every run.
#
# POSIX sh, so it runs under dash, bash, zsh and busybox alike. No bashisms. The
# whole body is one routine invoked on the last line, so a download cut short
# defines nothing that runs.
set -eu

say() { printf '%s\n' "uffici-install: $*"; }
# The message is the first argument, the exit status the optional second — never printed.
die() { printf '%s\n' "uffici-install: $1" >&2; exit "${2:-1}"; }
need() { command -v "$1" >/dev/null 2>&1 || die "$1 is needed and not on the PATH" 2; }
# Said only with --verbose. A download's address carries no token: the token
# reaches curl on stdin.
verbose_say() { if [ "${verbose:-no}" = yes ]; then say "$*"; fi; }

main() {
  repo="${UFFICI_COMPANION_REPO:-uffici-ai/uffici-companion}"
  base="${UFFICI_RELEASES_BASE_URL:-https://github.com}"
  api="${UFFICI_RELEASES_API_URL:-https://api.github.com}"
  version="${UFFICI_VERSION:-}"
  version_from="UFFICI_VERSION"
  default_gateway="https://agents.uffici.ai"
  prefix="${UFFICI_INSTALL_PREFIX:-$HOME/.local}"
  token="${UFFICI_GITHUB_TOKEN:-}"
  dev_identity="${UFFICI_DEV_RELEASE_IDENTITY:-}"
  # 🔴 The signer is pinned, whatever repository the release is fetched from:
  # Uffici's release workflow, at a release tag, on GitHub Actions.
  issuer="https://token.actions.githubusercontent.com"
  official_workflow="https://github.com/uffici-ai/uffici-companion/.github/workflows/release.yml"

  # The redirects move where the files come from, so each must be https —
  # plain http only on loopback, where a test serves a release.
  for origin in "$base" "$api"; do
    secure_origin "$origin" \
      || die "$origin is not an https origin — UFFICI_RELEASES_BASE_URL and UFFICI_RELEASES_API_URL take https only, with no user name in them" 2
  done
  case "$repo" in
    */*/*|/*|*/) die "UFFICI_COMPANION_REPO is \"$repo\"; it names a repository as owner/name" 2 ;;
    */*) ;;
    *) die "UFFICI_COMPANION_REPO is \"$repo\"; it names a repository as owner/name" 2 ;;
  esac

  need curl
  need tar
  need uname
  need mktemp

  # 🔴 Never as root through sudo: the companion is installed for the user who runs the line,
  # and serves THAT user's harness — under sudo it would be root's service, pointed at root's
  # harness, while the harness runs as someone else. Root itself (a server where the harness
  # runs as root) and `sudo -u <user>` are fine.
  if [ -n "${SUDO_USER:-}" ] && [ "$(id -u)" = 0 ]; then
    die "do not run this with sudo: run it as $SUDO_USER, the user that runs your harness. If your harness runs as root, run the line from a root login, or with env -u SUDO_USER" 2
  fi

  # ── What was asked ──────────────────────────────────────────────────────
  # A pairing code from the portal asks nothing — the administrator who issued
  # it chose the agent — so, like --yes, it needs no terminal. The code is a
  # secret: `shown` is the argument list with it masked, and it is the only
  # form of the arguments this script ever prints.
  dry_run=no; verbose=no; needs_answer=yes; shown=""; mask_next=no
  # The code in the environment is handed over as it is — `exec` keeps the
  # environment — and, like --pairing-code, asks nothing.
  [ -n "${UFFICI_PAIRING_CODE:-}" ] && needs_answer=no
  gateway=""; version_arg=""; home_arg=""; take=""; code_flag=no
  for arg in "$@"; do
    case "$take" in
      gateway) gateway="$arg" ;;
      version) version_arg="$arg" ;;
      home) home_arg="$arg" ;;
    esac
    take=""
    case "$arg" in
      --dry-run) dry_run=yes ;;
      --verbose) verbose=yes ;;
      --yes|--no-pair) needs_answer=no ;;
      --pairing-code|--pairing-code=*) needs_answer=no; code_flag=yes ;;
      --gateway-url) take=gateway ;;
      --gateway-url=*) gateway="${arg#--gateway-url=}" ;;
      --home) take=home ;;
      --home=*) home_arg="${arg#--home=}" ;;
      --version) take=version ;;
      --version=*) version_arg="${arg#--version=}" ;;
    esac
    if [ "$mask_next" = yes ]; then
      arg="****-****"; mask_next=no
    else
      case "$arg" in
        --pairing-code) mask_next=yes ;;
        --pairing-code=*) arg="--pairing-code=****-****" ;;
      esac
    fi
    shown="${shown:+$shown }$arg"
  done
  [ "$dry_run" = yes ] && needs_answer=no

  # ── This machine ────────────────────────────────────────────────────────
  case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) die "$(uname -s) is not supported; the companion runs on Linux and macOS" 2 ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) die "$(uname -m) is not a supported architecture" 2 ;;
  esac
  case "$os/$arch" in
    linux/amd64|linux/arm64|darwin/arm64) ;;
    *) die "$os/$arch has no release; supported: linux/amd64, linux/arm64, darwin/arm64" 2 ;;
  esac
  asset="uffici_${os}_${arch}.tar.gz"

  work=$(mktemp -d "${TMPDIR:-/tmp}/uffici-install.XXXXXX")
  trap 'rm -rf "$work"' EXIT
  trap 'rm -rf "$work"; exit 130' INT TERM

  # Pairing asks "install this key?" on stdin. Under `curl | sh` stdin is the
  # pipe the script came down, already at its end, and an empty answer is a no
  # — after an administrator has already approved the code. So the answer is
  # read from the terminal, and with no terminal at all the run is refused
  # before anything is downloaded, naming the two ways out.
  answer_from=""
  if [ "$needs_answer" = yes ] && [ ! -t 0 ]; then
    if (: </dev/tty) 2>/dev/null; then
      answer_from=/dev/tty
    else
      die "pairing needs a terminal to confirm which agent the key is for, and this run has none. Re-run with --yes to skip the question, with --no-pair if the key is already in place, or run \`uffici setup\` yourself from a terminal." 2
    fi
  fi

  # ── Which gateway, and which release it names ───────────────────────────
  # --gateway-url, UFFICI_GATEWAY_URL, the one a previous setup recorded, the
  # production default — named, with where it came from, before anything is
  # downloaded. The gateway names the release its machines run; `uffici setup`
  # is handed the same version, so both agree.
  if [ -n "$gateway" ]; then gateway_from="from --gateway-url"
  elif [ -n "${UFFICI_GATEWAY_URL:-}" ]; then gateway="$UFFICI_GATEWAY_URL"; gateway_from="from UFFICI_GATEWAY_URL"
  else
    # The record setup will read: its --home, else UFFICI_HOME, else the default.
    record="${home_arg:-${UFFICI_HOME:-$HOME/.uffici}}/setup.json"
    if [ -f "$record" ]; then
      gateway=$(sed -n 's/.*"gatewayUrl"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$record" | head -n 1)
    fi
    # Else the first other agent's home on this machine (#3426): one program
    # serves one agents gateway.
    if [ -z "$gateway" ] && [ -z "$home_arg" ] && [ -z "${UFFICI_HOME:-}" ]; then
      for record in "$HOME/.uffici-profiles"/*/setup.json; do
        [ -f "$record" ] || continue
        gateway=$(sed -n 's/.*"gatewayUrl"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$record" | head -n 1)
        [ -n "$gateway" ] && break
      done
    fi
    if [ -n "$gateway" ]; then gateway_from="recorded in setup.json"; else gateway="$default_gateway"; gateway_from="the default"; fi
  fi
  gateway="${gateway%/}"
  say "agents gateway: $gateway ($gateway_from)"
  if [ -n "${UFFICI_PAIRING_CODE:-}" ]; then say "pairing code: ****-**** (from UFFICI_PAIRING_CODE)"; fi
  if [ -n "$dev_identity" ]; then
    say "WARNING: UFFICI_DEV_RELEASE_IDENTITY is set — a release signed by \"$dev_identity\" is accepted instead of Uffici's release workflow. This is a development switch; unset it on any real machine."
  fi

  if [ -n "$version_arg" ]; then version="$version_arg"; version_from="--version"; fi
  if [ -n "$version" ]; then
    say "version: $version, named with $version_from"
  else
    say "version: the latest stable release"
    ask_gateway
  fi

  if [ -n "$version" ]; then say "fetching uffici $version for $os/$arch from $repo"; else say "fetching the latest uffici for $os/$arch from $repo"; fi
  # 🔴 With cosign, the latest is named BEFORE anything is fetched (#3118
  # review): every file comes from that one tag, and its signature is held to
  # the workflow at exactly that tag — never to "any release tag", which an
  # older release marked latest would satisfy.
  release_tag=""
  if [ -z "$version" ] && command -v cosign >/dev/null 2>&1; then
    resolve_latest_tag
    say "the latest release is v$release_tag"
  fi
  fetch checksums.txt "$work/checksums.txt"

  # ── Verifying ───────────────────────────────────────────────────────────
  # 🔴 The signature first: the checksum list is trusted only once its bundle
  # proves Uffici's release workflow signed exactly those bytes. Without cosign
  # this script cannot check it, and says so — the binary it installs then
  # verifies every release it downloads itself (the plugin now, and every
  # upgrade), with no cosign needed.
  verify_signature
  fetch "$asset" "$work/$asset"
  expected=$(grep -E "[[:space:]]\*?$asset\$" "$work/checksums.txt" | head -n 1 | cut -d' ' -f1)
  [ -n "$expected" ] || die "checksums.txt of the release does not list $asset — refusing an asset the release did not vouch for"
  actual=$(sha256_of "$work/$asset")
  [ "$actual" = "$expected" ] || die "$asset does not match its published checksum — refusing to install it"
  say "checksum verified"

  mkdir -p "$work/unpacked"
  tar -xzf "$work/$asset" -C "$work/unpacked"
  [ -f "$work/unpacked/uffici" ] || die "the archive holds no uffici binary"
  chmod 0755 "$work/unpacked/uffici"

  # A named version travels to setup, so the plugin follows the same release —
  # to a binary that knows the flag: an older release's setup would refuse it.
  if [ -n "$version" ] && [ -z "$version_arg" ]; then
    if "$work/unpacked/uffici" setup -h 2>&1 | grep -q '^  -version'; then
      set -- "$@" --version "$version"
      shown="$shown --version $version"
    else
      say "uffici $version does not take setup --version; its setup chooses the plugin's version itself"
    fi
  fi

  # --verbose reaches a setup that knows it; an older one would refuse the
  # unknown flag, so it is taken out of what that setup is handed.
  if [ "$verbose" = yes ] && ! "$work/unpacked/uffici" setup -h 2>&1 | grep -q '^  -verbose'; then
    for arg in "$@"; do
      shift
      [ "$arg" = --verbose ] || set -- "$@" "$arg"
    done
    shown=$(printf '%s' "$shown" | sed 's/ *--verbose//g')
    say "this uffici's setup does not take --verbose; it runs without it"
  fi

  # A code in the environment reaches a setup that reads it; an older one (a
  # gateway rolled back past #3119) is handed it as the flag it knows — in the
  # process list, the price of that older release.
  if [ -n "${UFFICI_PAIRING_CODE:-}" ] && [ "$code_flag" = no ] \
    && ! "$work/unpacked/uffici" setup -h 2>&1 | grep -q 'UFFICI_PAIRING_CODE'; then
    set -- "$@" --pairing-code "$UFFICI_PAIRING_CODE"
    shown="$shown --pairing-code ****-****"
    say "this uffici does not read UFFICI_PAIRING_CODE; its setup is handed the code as --pairing-code"
  fi

  # ── A dry run installs nothing: the unpacked binary only tells ──────────
  if [ "$dry_run" = yes ]; then
    say "dry run: would install $prefix/bin/uffici ($("$work/unpacked/uffici" -version 2>/dev/null || echo 'version unknown')), then run: uffici setup $shown"
    "$work/unpacked/uffici" setup "$@"
    return $?
  fi

  # ── The machine's other agents first (#3426) ────────────────────────────
  # The program is every agent's on this machine. The INSTALLED program is asked
  # whether its homes allow this one — the same version rules and the same
  # agents gateway — before anything is replaced; a program too old to know
  # several homes has one, and is replaced as before.
  if [ -x "$prefix/bin/uffici" ] && "$prefix/bin/uffici" profiles -h 2>&1 | grep -q 'check-install'; then
    target="${version:-$release_tag}"
    [ -n "$target" ] || target=$("$work/unpacked/uffici" -version 2>/dev/null | sed -n 's/^[^ ]* v*\([0-9][^ ]*\).*/\1/p')
    if ! refusal=$("$prefix/bin/uffici" profiles --check-install --gateway-url "$gateway" ${target:+--version "$target"} 2>&1); then
      die "${refusal#uffici: }" 2
    fi
  fi

  # ── Installing ──────────────────────────────────────────────────────────
  mkdir -p "$prefix/bin"
  cp "$work/unpacked/uffici" "$prefix/bin/uffici.new"
  mv -f "$prefix/bin/uffici.new" "$prefix/bin/uffici"
  say "installed $prefix/bin/uffici ($("$prefix/bin/uffici" -version 2>/dev/null || echo 'version unknown'))"
  case ":$PATH:" in
    *":$prefix/bin:"*) ;;
    *) say "note: $prefix/bin is not on your PATH: run uffici by its full path, for example $prefix/bin/uffici doctor, or add $prefix/bin to your PATH" ;;
  esac

  # ── Handing over ────────────────────────────────────────────────────────
  # `exec` replaces this shell, so the EXIT trap would never run: clean up
  # first, then drop the traps.
  say "handing over to: uffici setup $shown"
  rm -rf "$work"
  trap - EXIT INT TERM
  if [ -n "$answer_from" ]; then
    exec "$prefix/bin/uffici" setup "$@" <"$answer_from"
  fi
  exec "$prefix/bin/uffici" setup "$@"
}

# ask_gateway asks the agents gateway which release its machines run
# (`GET <gateway>/v1/release`) and says it in ONE line — information only: no
# version named installs the latest stable release, whatever the gateway runs,
# so one script behaves the same against every agents gateway.
# 🔴 The GitHub token is never sent to it.
ask_gateway() {
  secure_origin "$gateway" || { say "the agents gateway $gateway is not an https origin"; return 0; }
  answer=$(curl -fsS --max-time 10 -H "Accept: application/json" "$gateway/v1/release" 2>/dev/null) || {
    say "the agents gateway $gateway could not be reached"
    return 0
  }
  flat=$(printf '%s' "$answer" | tr -d '\n\r\t ')
  channel=$(printf '%s' "$flat" | sed -n 's/.*"channel":"\([a-z]*\)".*/\1/p')
  named=$(printf '%s' "$flat" | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')
  if [ -z "$channel" ]; then
    say "the agents gateway $gateway sent an answer that is not a release"
  elif [ -z "$named" ]; then
    say "the agents gateway $gateway (channel $channel) names no version"
  elif ! printf '%s\n' "$named" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'; then
    say "the agents gateway $gateway names \"$named\", which is not a release version"
  else
    say "the agents gateway $gateway runs $named (channel $channel); to install that build instead, name it: UFFICI_VERSION=$named"
  fi
}

# no_stable_release is the refusal when no version was named and the
# repository has no stable release: never a fallback to a prerelease.
no_stable_release() {
  die "no stable release of ${repo##*/} exists yet — name the build to install with --version <v> (uffici upgrade, uffici setup or the installer), or UFFICI_VERSION=<v> in front of the installer" 2
}

# no_assets_yet <asset name> is the refusal for a named release whose files are
# not there: a release's assets are built a few minutes after its tag, and a
# gateway names the version the moment it deploys.
no_assets_yet() {
  die "release v$version has no assets yet, or there is no such release ($1 could not be downloaded) — a release's files are published a few minutes after it is tagged; try again in a few minutes, or check the version"
}

# fetch <asset name> <destination file>
#
# Without a token: the public download URL. With one (a private repository):
# the release listing through the API, then the asset by its API URL. 🔴 The
# token reaches curl through its config on stdin (`-K -`), never as an
# argument: an argument is readable by every local user in the process list.
fetch() {
  if [ -n "$token" ]; then
    if [ -n "${version:-$release_tag}" ]; then rel="tags/v${version:-$release_tag}"; else rel="latest"; fi
    listing=$(printf 'header = "Authorization: Bearer %s"\nheader = "Accept: application/vnd.github+json"\n' "$token" \
      | curl -fsSL -K - "$api/repos/$repo/releases/$rel") || {
      [ -n "$version" ] && no_assets_yet "$1"
      [ -z "$release_tag" ] && no_stable_release
      die "the release listing of $repo could not be read (is the token right?)"
    }
    # Flatten the JSON, drop the nested objects an asset carries (its
    # uploader), then take the `url` of the object whose `name` is the asset.
    url=$(printf '%s' "$listing" | tr -d '\n ' | sed -E 's/"[A-Za-z_]+":\{[^{}]*\}//g' \
      | sed -n 's/.*"url":"\([^"]*\)"[^{}]*"name":"'"$1"'".*/\1/p')
    if [ -z "$url" ]; then
      [ -n "$version" ] && no_assets_yet "$1"
      die "the release of $repo has no asset named $1"
    fi
    case "$url" in
      "$api"/repos/*) ;;
      *) die "the release listing names an asset outside $api — refusing it" ;;
    esac
    verbose_say "downloading $1 from $url"
    printf 'header = "Authorization: Bearer %s"\nheader = "Accept: application/octet-stream"\n' "$token" \
      | curl -fsSL -K - -o "$2" "$url" \
      || die "downloading $1 failed"
  else
    if [ -n "${version:-$release_tag}" ]; then dl_path="releases/download/v${version:-$release_tag}/$1"; else dl_path="releases/latest/download/$1"; fi
    verbose_say "downloading $1 from $base/$repo/$dl_path"
    curl -fsSL -o "$2" "$base/$repo/$dl_path" || {
      [ -n "$version" ] && no_assets_yet "$1"
      [ -z "$release_tag" ] && no_stable_release
      die "downloading $1 from $repo failed (see $base/$repo/releases)"
    }
  fi
  verbose_say "downloaded $1 ($(wc -c <"$2" | tr -d ' ') bytes)"
}

# verify_signature checks checksums.txt against its Sigstore bundle with cosign,
# pinned to the release workflow's identity at this release's tag (any release
# tag on the latest path, where no version was named), or says plainly that it
# could not.
verify_signature() {
  if ! command -v cosign >/dev/null 2>&1; then
    printf '%s\n' "uffici-install: WARNING: signature NOT verified — cosign is not on the PATH, so the uffici binary about to be installed is checked only against a checksum list from the same release, which proves it intact but not that Uffici published it. Install cosign (https://docs.sigstore.dev/cosign/system_config/installation/) and run the line again, or verify the archive's .sigstore.json bundle yourself (see the README's Security posture); uffici setup and uffici upgrade verify every release they download themselves." >&2
    return 0
  fi
  if [ -n "$dev_identity" ]; then
    # Anchored: the switch names a WHOLE identity, never a substring of one.
    identity_flag=--certificate-identity-regexp; identity="^(?:$dev_identity)\$"
  else
    identity_flag=--certificate-identity; identity="$official_workflow@refs/tags/v${version:-$release_tag}"
  fi
  fetch checksums.txt.sigstore.json "$work/checksums.txt.sigstore.json"
  cosign verify-blob --bundle "$work/checksums.txt.sigstore.json" \
    "$identity_flag" "$identity" --certificate-oidc-issuer "$issuer" \
    "$work/checksums.txt" >"$work/cosign.log" 2>&1 \
    || die "the signature on checksums.txt was not made by $identity — refusing to install. cosign said: $(tail -n 1 "$work/cosign.log")"
  say "signature verified: checksums.txt was signed by $identity"
}

# secure_origin <url> holds for an https origin, or plain http on this machine's
# loopback address with a numeric port — and never for one carrying a user
# name: `http://localhost:1@evil.example` is evil.example, in the clear.
secure_origin() {
  case "$1" in *@*) return 1 ;; esac
  case "$1" in https://?*) return 0 ;; esac
  for loopback in 127.0.0.1 localhost '[::1]'; do
    case "$1" in
      "http://$loopback:"*)
        port="${1#"http://$loopback:"}"; port="${port%%/*}"
        case "$port" in ''|*[!0-9]*) return 1 ;; esac
        return 0 ;;
    esac
  done
  return 1
}

# resolve_latest_tag sets release_tag to the version of the repository's latest
# release. 🔴 From the web's redirect (`releases/latest` → `releases/tag/vX.Y.Z`),
# which needs no API budget (#3118 review): GitHub's anonymous API allows 60
# requests an hour per address, so a machine behind a shared address would fail
# here for HAVING cosign while one without it installed. The API — with the
# token on stdin — only for a private repository, which has no anonymous redirect.
resolve_latest_tag() {
  if [ -n "$token" ]; then
    listing=$(printf 'header = "Authorization: Bearer %s"\nheader = "Accept: application/vnd.github+json"\n' "$token" \
      | curl -fsSL -K - "$api/repos/$repo/releases/latest") || no_stable_release
    release_tag=$(printf '%s' "$listing" | tr -d '\n\r\t ' \
      | sed -n 's/.*"tag_name":"v\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)".*/\1/p' | head -n 1)
  else
    # -I: the headers only; no -L: the redirect itself is the answer.
    headers=$(curl -fsSI "$base/$repo/releases/latest") || no_stable_release
    release_tag=$(printf '%s\n' "$headers" | tr -d '\r' \
      | sed -n 's|^[Ll][Oo][Cc][Aa][Tt][Ii][Oo][Nn]:[[:space:]]*[^[:space:]]*/releases/tag/v\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)[[:space:]]*$|\1|p' \
      | head -n 1)
  fi
  # With no stable release, GitHub's `releases/latest` redirects to the list of
  # releases rather than a tag: never a guess, and never a prerelease.
  [ -n "$release_tag" ] || no_stable_release
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | cut -d' ' -f1
  else die "neither sha256sum nor shasum is available to verify the download" 2
  fi
}

main "$@"
