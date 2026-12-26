#!/usr/bin/env bash
set -euo pipefail

REPO="${AISTUDIO2API_REPO:-Rynne25/AIStudio2API}"
TAG="${AISTUDIO2API_TAG:-latest}"
INSTALL_DIR="${AISTUDIO2API_DIR:-$HOME/.local/share/aistudio2api}"
BIN_DIR="${AISTUDIO2API_BIN_DIR:-$HOME/.local/bin}"
NO_LAUNCH="${AISTUDIO2API_NO_LAUNCH:-0}"
INSTALL_DEPS="${AISTUDIO2API_INSTALL_DEPS:-1}"

log() {
  printf '[AIStudio2API] %s\n' "$*"
}

fail() {
  printf '[AIStudio2API] ERROR: %s\n' "$*" >&2
  exit 1
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --repo) REPO="$2"; shift 2 ;;
    --tag) TAG="$2"; shift 2 ;;
    --dir) INSTALL_DIR="$2"; shift 2 ;;
    --bin-dir) BIN_DIR="$2"; shift 2 ;;
    --no-launch) NO_LAUNCH=1; shift ;;
    --no-deps) INSTALL_DEPS=0; shift ;;
    -h|--help)
      cat <<'EOF'
Usage: install.sh [options]
  --repo OWNER/REPO   GitHub repo (default: Rynne25/AIStudio2API)
  --tag TAG           Release tag or "latest" (default: latest)
  --dir PATH          Install directory (default: ~/.local/share/aistudio2api)
  --bin-dir PATH      Symlink directory (default: ~/.local/bin)
  --no-launch         Do not start the service after installing
  --no-deps           Skip installing Linux Camoufox system libraries
EOF
      exit 0
      ;;
    *) fail "Unknown option: $1" ;;
  esac
done

command -v curl >/dev/null 2>&1 || fail "curl is required"
command -v tar >/dev/null 2>&1 || fail "tar is required"

case "$(uname -s)" in
  Linux) OS="linux" ;;
  Darwin) OS="darwin" ;;
  *) fail "Unsupported OS: $(uname -s). On Windows, use scripts/install.ps1." ;;
esac

case "$(uname -m)" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *) fail "Unsupported CPU architecture: $(uname -m)" ;;
esac

if [[ "$TAG" == "latest" ]]; then
  API_URL="https://api.github.com/repos/${REPO}/releases/latest"
else
  API_URL="https://api.github.com/repos/${REPO}/releases/tags/${TAG}"
fi

log "Fetching release metadata from ${REPO} (${TAG})..."
META="$(curl -fsSL -H 'User-Agent: AIStudio2API-Installer' "$API_URL")"

if command -v jq >/dev/null 2>&1; then
  VERSION="$(jq -r '.tag_name // empty' <<< "$META")"
  ASSET_URL="$(jq -r --arg os "$OS" --arg arch "$ARCH" '
    (.assets[] | select(.name | endswith("-" + $os + "-" + $arch + ".tar.gz")) | .browser_download_url) // empty
  ' <<< "$META" | head -n1)"
  ASSET_NAME="$(jq -r --arg os "$OS" --arg arch "$ARCH" '
    (.assets[] | select(.name | endswith("-" + $os + "-" + $arch + ".tar.gz")) | .name) // empty
  ' <<< "$META" | head -n1)"
  ASSET_DIGEST="$(jq -r --arg name "$ASSET_NAME" '
    (.assets[] | select(.name == $name) | .digest // empty)
  ' <<< "$META" | head -n1)"
elif command -v python3 >/dev/null 2>&1; then
  read -r VERSION ASSET_NAME ASSET_URL ASSET_DIGEST < <(python3 -c '
import json, sys
data = json.load(sys.stdin)
os_name, arch = sys.argv[1], sys.argv[2]
suffix = f"-{os_name}-{arch}.tar.gz"
asset = next((a for a in data.get("assets", []) if a.get("name","").endswith(suffix)), {})
print(data.get("tag_name",""), asset.get("name",""), asset.get("browser_download_url",""), asset.get("digest") or "")
' "$OS" "$ARCH" <<< "$META")
else
  fail "Either jq or python3 is required to parse release metadata"
fi

[[ -n "$VERSION" && -n "$ASSET_URL" ]] || fail "No ${OS}-${ARCH}.tar.gz asset found for ${TAG} in ${REPO}"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

ARCHIVE="${TMP_DIR}/${ASSET_NAME}"
log "Downloading ${ASSET_NAME}..."
curl -fL --retry 3 -H 'User-Agent: AIStudio2API-Installer' -o "$ARCHIVE" "$ASSET_URL"

if [[ "$ASSET_DIGEST" == sha256:* ]]; then
  EXPECTED="${ASSET_DIGEST#sha256:}"
  if command -v sha256sum >/dev/null 2>&1; then
    ACTUAL="$(sha256sum "$ARCHIVE" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    ACTUAL="$(shasum -a 256 "$ARCHIVE" | awk '{print $1}')"
  else
    ACTUAL=""
  fi
  if [[ -n "$ACTUAL" ]]; then
    [[ "$ACTUAL" == "$EXPECTED" ]] || fail "SHA-256 mismatch: expected ${EXPECTED}, got ${ACTUAL}"
    log "SHA-256 verified."
  fi
fi

log "Extracting package..."
mkdir -p "${TMP_DIR}/extract"
tar -xzf "$ARCHIVE" -C "${TMP_DIR}/extract"
NEW_BIN="$(find "${TMP_DIR}/extract" -type f -name aistudio2api | head -n1)"
[[ -n "$NEW_BIN" ]] || fail "aistudio2api binary not found inside ${ASSET_NAME}"

mkdir -p "$INSTALL_DIR" "$BIN_DIR"
TARGET_BIN="${INSTALL_DIR}/aistudio2api"
chmod +x "$NEW_BIN"
mv -f "$NEW_BIN" "$TARGET_BIN"
ln -sf "$TARGET_BIN" "${BIN_DIR}/aistudio2api"

if [[ ! -f "${INSTALL_DIR}/.env" ]]; then
  cat > "${INSTALL_DIR}/.env" <<'EOF'
AISTUDIO_AUTH_STATES=auth
LISTEN_ADDR=127.0.0.1:2048
PREVIEW_LISTEN_ADDR=127.0.0.1:2050
AUTO_START=true
LOG_FILE=true
DISCOVER_HIDDEN_MODELS=true
FIRST_EVENT_HEDGE=auto
FIRST_EVENT_TIMEOUT=75
ANTIGRAVITY_MITM_ENABLED=true
ANTIGRAVITY_MITM_LISTEN=:443
ANTIGRAVITY_MITM_DIR=runtime/mitm
ANTIGRAVITY_MITM_HOSTS_AUTO=true
ANTIGRAVITY_MITM_FAILSAFE=true
TOKEN_SAVER_ENABLED=true
TOKEN_SAVER_CONFIG=runtime/token-saver/config.json
EOF
fi

MITM_DIR="${INSTALL_DIR}/runtime/mitm"
CUSTOM_MODELS_PATH="${MITM_DIR}/custom-models.json"
if [[ ! -f "$CUSTOM_MODELS_PATH" ]]; then
  mkdir -p "$MITM_DIR"
  cat > "$CUSTOM_MODELS_PATH" <<'EOF'
{
  "antigravity": [
    {
      "id": "9r-aistudio2api-gemini-3.8-flash",
      "displayName": "Gemini 3.8 Flash",
      "targetModel": "aistudio2api/gemini-3.8-flash",
      "tagTitle": "AIStudio",
      "supportsImages": true,
      "supportsThinking": true,
      "thinkingLevels": ["low", "medium", "high"],
      "thinkingBudget": 24576,
      "maxTokens": 1048576,
      "maxOutputTokens": 65535,
      "enabled": true
    },
    {
      "id": "9r-gemini-4-neon",
      "displayName": "Gemini 4 Neon",
      "targetModel": "aistudio2api/gemini-4-neon",
      "tagTitle": "AIStudio",
      "supportsImages": true,
      "supportsThinking": true,
      "thinkingLevels": ["low", "medium", "high", "xhigh"],
      "thinkingBudget": 24576,
      "maxTokens": 1048576,
      "maxOutputTokens": 65535,
      "enabled": true
    },
    {
      "id": "9r-gemini-4-hydrogen",
      "displayName": "Gemini 4 Hydrogen",
      "targetModel": "aistudio2api/gemini-4-hydrogen",
      "tagTitle": "AIStudio",
      "supportsImages": true,
      "supportsThinking": true,
      "thinkingLevels": ["low", "medium", "high", "xhigh"],
      "thinkingBudget": 24576,
      "maxTokens": 1048576,
      "maxOutputTokens": 65535,
      "enabled": true
    },
    {
      "id": "9r-aistudio2api-gemini-3.1-pro-preview",
      "displayName": "Gemini 3.1 Pro Preview",
      "targetModel": "aistudio2api/gemini-3.1-pro-preview",
      "tagTitle": "AIStudio",
      "supportsImages": true,
      "supportsThinking": true,
      "thinkingLevels": ["low", "medium", "high", "xhigh"],
      "thinkingBudget": 24576,
      "maxTokens": 1048576,
      "maxOutputTokens": 65535,
      "enabled": true
    },
    {
      "id": "9r-gemini-helium",
      "displayName": "Gemini Helium",
      "targetModel": "aistudio2api/gemini-helium",
      "tagTitle": "AIStudio",
      "supportsImages": true,
      "supportsThinking": true,
      "thinkingLevels": ["low", "medium", "high", "xhigh"],
      "thinkingBudget": 24576,
      "maxTokens": 1048576,
      "maxOutputTokens": 65535,
      "enabled": true
    },
    {
      "id": "9r-gemini-4-carbon",
      "displayName": "Gemini 4 Carbon",
      "targetModel": "aistudio2api/gemini-4-carbon",
      "tagTitle": "AIStudio",
      "supportsImages": true,
      "supportsThinking": true,
      "thinkingLevels": ["low", "medium", "high"],
      "thinkingBudget": 24576,
      "maxTokens": 1048576,
      "maxOutputTokens": 65535,
      "enabled": false
    },
    {
      "id": "9r-gemini-4-argon",
      "displayName": "Gemini 4 Argon",
      "targetModel": "aistudio2api/gemini-4-argon",
      "tagTitle": "AIStudio",
      "supportsImages": true,
      "supportsThinking": true,
      "thinkingLevels": ["low", "medium", "high", "xhigh"],
      "thinkingBudget": 24576,
      "maxTokens": 1048576,
      "maxOutputTokens": 65535,
      "enabled": false
    }
  ]
}
EOF
  log "Seeded default Antigravity models: ${CUSTOM_MODELS_PATH}"
fi

if [[ "$OS" == "linux" && "$INSTALL_DEPS" == "1" ]] && command -v apt-get >/dev/null 2>&1; then
  log "Checking Debian/Ubuntu runtime libraries for Camoufox..."
  if [[ "$(id -u)" -eq 0 ]]; then
    apt-get update -qq && apt-get satisfy -y -qq "libgtk-3-0, libasound2t64 | libasound2, libx11-xcb1, xvfb" || true
  elif command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
    sudo apt-get update -qq && sudo apt-get satisfy -y -qq "libgtk-3-0, libasound2t64 | libasound2, libx11-xcb1, xvfb" || true
  else
    log "Note: if Camoufox login fails, run: sudo apt-get update && sudo apt-get satisfy -y 'libgtk-3-0, libasound2t64 | libasound2, libx11-xcb1, xvfb'"
  fi
fi

log "Installed AIStudio2API ${VERSION} to ${INSTALL_DIR}"
log "Symlink: ${BIN_DIR}/aistudio2api"
log "Config : ${INSTALL_DIR}/.env"
log "UI/API : http://127.0.0.1:2048"

if [[ "$NO_LAUNCH" != "1" ]]; then
  log "Starting AIStudio2API..."
  cd "$INSTALL_DIR"
  exec "$TARGET_BIN"
fi
