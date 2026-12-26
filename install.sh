#!/usr/bin/env bash
# oci-helper-go — one-line install script
# Usage: curl -fsSL https://raw.githubusercontent.com/viogus/oci-helper-go/main/install.sh | bash
# See --help for options.

set -euo pipefail

# ── Color helpers ────────────────────────────────────────────────────────────
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
BOLD='\033[1m'
NC='\033[0m' # No Color

info()    { printf "${GREEN}[INFO]${NC}    %s\n" "$*"; }
warn()    { printf "${YELLOW}[WARN]${NC}    %s\n" "$*"; }
error()   { printf "${RED}[ERROR]${NC}   %s\n" "$*"; }
step()    { printf "${CYAN}==>${NC} %s\n" "$*"; }

# ── Defaults ─────────────────────────────────────────────────────────────────
REPO="viogus/oci-helper-go"
IMAGE="ghcr.io/viogus/oci-helper-go"
BINARY_NAME="oci-helper"
INSTALL_DIR="/usr/local/bin"
ENV_FILE="/etc/oci-helper/env"
SERVICE_FILE="/etc/systemd/system/oci-helper.service"
APP_DIR="/app/oci-helper"

MODE=""                # docker, bare (auto-detected)
PORT="8818"
USERNAME="admin"
PASSWORD=""
DB_PATH="/app/oci-helper/oci-helper.db"
KEYS_DIR_OVERRIDE="/app/oci-helper/keys"
VERSION="latest"
DO_UNINSTALL=false
SKIP_SYSTEMD=false
SKIP_CHECKSUM=false
SSH_KEY_ENC_KEY=""

# ── Usage ────────────────────────────────────────────────────────────────────
usage() {
    cat <<EOF
${BOLD}oci-helper-go install script${NC}

Usage: curl -fsSL https://raw.githubusercontent.com/viogus/oci-helper-go/main/install.sh | bash -s -- [FLAGS]

${BOLD}Flags:${NC}
  --docker              Force Docker-based installation
  --bare                Force bare-metal (binary) installation
  --port PORT           Server port (default: 8818)
  --username USER       Admin username (default: admin)
  --password PASS       Admin password (auto-generated if omitted)
  --db-path PATH        SQLite database path (default: /app/oci-helper/oci-helper.db)
  --keys-dir PATH       OCI keys directory (default: /app/oci-helper/keys)
  --version X.Y.Z       Install specific version (default: latest)
  --skip-checksum       Allow bare-metal install without SHA256 verification
  --uninstall           Remove oci-helper completely
  --help                Show this help message

${BOLD}Examples:${NC}
  # Auto-detect mode (docker if available, else bare-metal)
  curl -fsSL https://.../install.sh | bash

  # Force bare-metal installation
  curl -fsSL https://.../install.sh | bash -s -- --bare

  # With flags
  curl -fsSL https://.../install.sh | bash -s -- --port 9090 --username myadmin

  # Uninstall
  curl -fsSL https://.../install.sh | bash -s -- --uninstall
EOF
}

require_arg() {
    if [[ $# -lt 2 || -z "$2" ]]; then
        error "Flag $1 requires a non-empty value."
        exit 1
    fi
}

# ── Argument parsing ─────────────────────────────────────────────────────────
while [[ $# -gt 0 ]]; do
    case "$1" in
        --docker)        MODE="docker"; shift ;;
        --bare)          MODE="bare"; shift ;;
        --port)          require_arg "$@"; PORT="$2"; shift 2 ;;
        --username)      require_arg "$@"; USERNAME="$2"; shift 2 ;;
        --password)      require_arg "$@"; PASSWORD="$2"; shift 2 ;;
        --db-path)       require_arg "$@"; DB_PATH="$2"; shift 2 ;;
        --keys-dir)      require_arg "$@"; KEYS_DIR_OVERRIDE="$2"; shift 2 ;;
        --version)       require_arg "$@"; VERSION="$2"; shift 2 ;;
        --skip-checksum) SKIP_CHECKSUM=true; shift ;;
        --uninstall)     DO_UNINSTALL=true; shift ;;
        --help)          usage; exit 0 ;;
        *)               error "Unknown flag: $1"; usage; exit 1 ;;
    esac
done

to_lower() {
    printf '%s' "$1" | tr '[:upper:]' '[:lower:]'
}

validate_inputs() {
    if [[ ! "$PORT" =~ ^[0-9]+$ ]] || (( PORT < 1 || PORT > 65535 )); then
        error "Invalid --port: must be an integer between 1 and 65535."
        exit 1
    fi
    if [[ "$VERSION" != "latest" && ! "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+([+-][A-Za-z0-9.-]+)?$ ]]; then
        error "Invalid --version: expected 'latest' or semver X.Y.Z."
        exit 1
    fi
    if [[ ! "$USERNAME" =~ ^[A-Za-z0-9._@-]{1,64}$ ]]; then
        error "Invalid --username: allowed characters are A-Za-z0-9._@- (1-64 chars)."
        exit 1
    fi
    if [[ -n "$PASSWORD" && ! "$PASSWORD" =~ ^[A-Za-z0-9._@+%=:/,!?-]{1,128}$ ]]; then
        error "Invalid --password: contains unsupported shell/env-file characters (avoid spaces, quotes, \$, \`, \\, newlines)."
        exit 1
    fi
    if [[ ! "$DB_PATH" =~ ^/[A-Za-z0-9._/@+-]+$ || "$DB_PATH" =~ (^|/)\.\.(/|$) ]]; then
        error "Invalid --db-path: must be an absolute path without '..', spaces, or control chars."
        exit 1
    fi
    if [[ ! "$KEYS_DIR_OVERRIDE" =~ ^/[A-Za-z0-9._/@+-]+$ || "$KEYS_DIR_OVERRIDE" =~ (^|/)\.\.(/|$) ]]; then
        error "Invalid --keys-dir: must be an absolute path without '..', spaces, or control chars."
        exit 1
    fi
}

# ── Require root ─────────────────────────────────────────────────────────────
require_root() {
    if [[ $EUID -ne 0 ]]; then
        error "This script must be run as root (use sudo)."
        exit 1
    fi
}

# ── Detect OS/Arch ───────────────────────────────────────────────────────────
detect_platform() {
    OS=$(uname -s | tr '[:upper:]' '[:lower:]')
    ARCH=$(uname -m)

    case "$ARCH" in
        x86_64|amd64)  GOARCH="amd64" ;;
        aarch64|arm64) GOARCH="arm64" ;;
        *) error "Unsupported architecture: $ARCH"; exit 1 ;;
    esac

    case "$OS" in
        linux)  GOOS="linux" ;;
        darwin) GOOS="darwin" ;;
        *) error "Unsupported OS: $OS (only linux and darwin are supported)"; exit 1 ;;
    esac

    info "Detected platform: ${GOOS}/${GOARCH}"
}

# ── Auto-detect docker availability ──────────────────────────────────────────
detect_docker() {
    if command -v docker &>/dev/null && docker info &>/dev/null 2>&1; then
        return 0
    fi
    return 1
}

# ── Generate password ────────────────────────────────────────────────────────
generate_password() {
    if [[ -n "$PASSWORD" ]]; then
        return
    fi
    # Generate a 24-character alphanumeric password
    PASSWORD=$(LC_ALL=C tr -dc 'A-Za-z0-9' < /dev/urandom | head -c 24)
}

# ── Load or generate external encryption key ─────────────────────────────────
ensure_encryption_key() {
    if [[ -f "$ENV_FILE" ]]; then
        local existing
        existing=$(awk -F= '/^OCI_SSH_KEY_ENCRYPTION_KEY=/{sub(/^OCI_SSH_KEY_ENCRYPTION_KEY=/,""); print; exit}' "$ENV_FILE" || true)
        if [[ -n "$existing" ]]; then
            SSH_KEY_ENC_KEY="$existing"
            return
        fi
    fi
    SSH_KEY_ENC_KEY=$(head -c 32 /dev/urandom | base64 | tr -d '\n')
}

# ── Check if already installed ───────────────────────────────────────────────
check_existing() {
    local installed=false

    # Check for binary
    if command -v "$BINARY_NAME" &>/dev/null; then
        installed=true
    fi

    # Check for docker container
    if command -v docker &>/dev/null && docker ps -a --format '{{.Names}}' 2>/dev/null | grep -qx 'oci-helper'; then
        installed=true
    fi

    if $installed; then
        warn "oci-helper appears to be already installed."
        printf "    Choose action: [R]einstall/upgrade  [C]ancel  "
        read -r answer
        case "$(to_lower "$answer")" in
            r|reinstall) info "Proceeding with reinstall/upgrade..." ;;
            *) info "Cancelled."; exit 0 ;;
        esac
    fi
}

# ── Stop & disable existing service ──────────────────────────────────────────
stop_existing() {
    # Stop and disable systemd service if it exists
    if systemctl is-active --quiet oci-helper 2>/dev/null; then
        step "Stopping existing oci-helper service..."
        systemctl stop oci-helper || true
    fi
    if systemctl is-enabled --quiet oci-helper 2>/dev/null; then
        systemctl disable oci-helper || true
    fi

    # Stop and remove docker container if it exists
    if command -v docker &>/dev/null; then
        if docker ps -a --format '{{.Names}}' 2>/dev/null | grep -qx 'oci-helper'; then
            step "Removing existing docker container..."
            docker stop oci-helper 2>/dev/null || true
            docker rm oci-helper 2>/dev/null || true
        fi
    fi
}

# ── Install via Docker ──────────────────────────────────────────────────────
install_docker() {
    step "Installing via Docker..."

    # Create directories with container UID ownership
    step "Creating directory structure..."
    local db_dir
    db_dir="$(dirname "$DB_PATH")"
    mkdir -p "$db_dir" "$KEYS_DIR_OVERRIDE"
    chown -R 65534:65534 "$db_dir" "$KEYS_DIR_OVERRIDE"
    chmod 700 "$KEYS_DIR_OVERRIDE"

    # Build volume mounts so custom --db-path / --keys-dir work with --read-only
    local volume_args="-v ${db_dir}:${db_dir}"
    if [[ "$KEYS_DIR_OVERRIDE" != "$db_dir" && "$KEYS_DIR_OVERRIDE" != "$db_dir/"* ]]; then
        volume_args="${volume_args} -v ${KEYS_DIR_OVERRIDE}:${KEYS_DIR_OVERRIDE}"
    fi

    # Pull image
    local image_tag="${IMAGE}:${VERSION}"
    step "Pulling Docker image: ${image_tag}..."
    docker pull "$image_tag"

    # Create env file for reference (also used by systemd docker mode)
    step "Writing environment file: ${ENV_FILE}..."
    mkdir -p "$(dirname "$ENV_FILE")"
    umask 077
    cat > "$ENV_FILE" <<EOF
PORT=${PORT}
OCI_USERNAME=${USERNAME}
OCI_PASSWORD=${PASSWORD}
OCI_SSH_KEY_ENCRYPTION_KEY=${SSH_KEY_ENC_KEY}
OCI_DB_PATH=${DB_PATH}
OCI_KEYS_DIR=${KEYS_DIR_OVERRIDE}
EOF
    chmod 600 "$ENV_FILE"
    umask 022

    # Write systemd unit that runs docker container
    step "Creating systemd service: ${SERVICE_FILE}..."
    cat > "$SERVICE_FILE" <<UNIT
[Unit]
Description=OCI Helper (Docker)
After=network.target docker.service
Requires=docker.service

[Service]
Type=simple
User=root
EnvironmentFile=-${ENV_FILE}
ExecStartPre=-/usr/bin/docker stop oci-helper
ExecStartPre=-/usr/bin/docker rm oci-helper
ExecStart=/usr/bin/docker run \\
  --name oci-helper \\
  --rm \\
  --read-only \\
  --cap-drop=ALL \\
  --security-opt=no-new-privileges:true \\
  --pids-limit=128 \\
  --memory=128m \\
  --tmpfs /tmp:size=16m,noexec,nosuid \\
  -p 127.0.0.1:\${PORT}:\${PORT} \\
  ${volume_args} \\
  --env-file ${ENV_FILE} \\
  ${image_tag}
ExecStop=/usr/bin/docker stop oci-helper
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
UNIT

    systemctl daemon-reload
    systemctl enable oci-helper
    systemctl start oci-helper

    info "Docker installation complete."
}

# ── Install bare-metal binary ───────────────────────────────────────────────
install_bare() {
    step "Installing bare-metal binary..."

    # Construct download URL
    local binary_name="oci-helper-${GOOS}-${GOARCH}"
    local release_base_url download_url
    if [[ "$VERSION" == "latest" ]]; then
        release_base_url="https://github.com/${REPO}/releases/latest/download"
    else
        release_base_url="https://github.com/${REPO}/releases/download/v${VERSION}"
    fi
    download_url="${release_base_url}/${binary_name}"

    # Download binary
    step "Downloading binary: ${download_url}..."
    local tmp_bin
    tmp_bin=$(mktemp)
    if ! curl -fsSL --retry 3 --retry-delay 2 -o "$tmp_bin" "$download_url" || [[ ! -s "$tmp_bin" ]]; then
        if [[ "$VERSION" != "latest" ]]; then
            # Try alternate release tag format without leading 'v'
            : > "$tmp_bin"
            release_base_url="https://github.com/${REPO}/releases/download/${VERSION}"
            download_url="${release_base_url}/${binary_name}"
            step "Retrying with URL: ${download_url}..."
            curl -fsSL --retry 3 --retry-delay 2 -o "$tmp_bin" "$download_url" || true
        fi
    fi

    if [[ ! -s "$tmp_bin" ]]; then
        error "Failed to download binary. Is the version/architecture correct?"
        error "Expected binary: ${binary_name}"
        rm -f "$tmp_bin"
        exit 1
    fi

    # Verify SHA256 checksum (fail closed unless --skip-checksum is passed).
    if $SKIP_CHECKSUM; then
        warn "Skipping SHA256 checksum verification (--skip-checksum)."
    else
        local sums_url tmp_sums expected_sum actual_sum
        sums_url="${release_base_url}/SHA256SUMS"
        tmp_sums=$(mktemp)
        if ! curl -fsSL --retry 2 -o "$tmp_sums" "$sums_url" 2>/dev/null || [[ ! -s "$tmp_sums" ]]; then
            if [[ "$VERSION" != "latest" && "$release_base_url" == *"/v${VERSION}" ]]; then
                sums_url="https://github.com/${REPO}/releases/download/${VERSION}/SHA256SUMS"
                curl -fsSL --retry 2 -o "$tmp_sums" "$sums_url" 2>/dev/null || true
            fi
        fi
        if [[ ! -s "$tmp_sums" ]]; then
            error "SHA256SUMS not available; refusing to install unverified binary (pass --skip-checksum to override)."
            rm -f "$tmp_bin" "$tmp_sums"
            exit 1
        fi
        expected_sum=$(awk -v f="${binary_name}" '$2 == f || $2 == "*"f {print $1; exit}' "$tmp_sums")
        if [[ ! "$expected_sum" =~ ^[0-9a-fA-F]{64}$ ]]; then
            error "Valid checksum entry for ${binary_name} not found in SHA256SUMS."
            rm -f "$tmp_bin" "$tmp_sums"
            exit 1
        fi
        if command -v sha256sum &>/dev/null; then
            actual_sum=$(sha256sum "$tmp_bin" | awk '{print $1}')
        elif command -v shasum &>/dev/null; then
            actual_sum=$(shasum -a 256 "$tmp_bin" | awk '{print $1}')
        else
            error "Neither sha256sum nor shasum is installed; cannot verify binary checksum."
            rm -f "$tmp_bin" "$tmp_sums"
            exit 1
        fi
        if [[ "$(to_lower "$actual_sum")" != "$(to_lower "$expected_sum")" ]]; then
            error "SHA256 checksum mismatch for ${binary_name}!"
            rm -f "$tmp_bin" "$tmp_sums"
            exit 1
        fi
        rm -f "$tmp_sums"
        info "SHA256 checksum verified."
    fi

    # Install binary (0755 so systemd User=nobody can execute it; mktemp creates 0600)
    step "Installing binary to ${INSTALL_DIR}/${BINARY_NAME}..."
    chmod 0755 "$tmp_bin"
    mv "$tmp_bin" "${INSTALL_DIR}/${BINARY_NAME}"

    # Create directories
    step "Creating directory structure..."
    mkdir -p "$(dirname "$DB_PATH")" "$KEYS_DIR_OVERRIDE"
    chmod 700 "$KEYS_DIR_OVERRIDE"
    if id nobody &>/dev/null; then
        chown -R "nobody:$(id -gn nobody)" "$(dirname "$DB_PATH")" "$KEYS_DIR_OVERRIDE"
    fi

    # Create env file
    step "Writing environment file: ${ENV_FILE}..."
    mkdir -p "$(dirname "$ENV_FILE")"
    umask 077
    cat > "$ENV_FILE" <<EOF
PORT=${PORT}
OCI_USERNAME=${USERNAME}
OCI_PASSWORD=${PASSWORD}
OCI_SSH_KEY_ENCRYPTION_KEY=${SSH_KEY_ENC_KEY}
OCI_DB_PATH=${DB_PATH}
OCI_KEYS_DIR=${KEYS_DIR_OVERRIDE}
EOF
    chmod 600 "$ENV_FILE"
    umask 022

    # Write systemd unit for bare-metal binary (Linux only)
    if ! $SKIP_SYSTEMD; then
        step "Creating systemd service: ${SERVICE_FILE}..."
        cat > "$SERVICE_FILE" <<UNIT
[Unit]
Description=OCI Helper
After=network.target

[Service]
Type=simple
User=nobody
EnvironmentFile=${ENV_FILE}
ExecStart=${INSTALL_DIR}/${BINARY_NAME}
NoNewPrivileges=true
CapabilityBoundingSet=
AmbientCapabilities=
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true
MemoryMax=128M
ReadWritePaths=$(dirname "$DB_PATH") ${KEYS_DIR_OVERRIDE}
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
UNIT

        systemctl daemon-reload
        systemctl enable oci-helper
        systemctl start oci-helper
    fi

    info "Bare-metal installation complete."
}

# ── Uninstall ────────────────────────────────────────────────────────────────
uninstall() {
    warn "This will remove oci-helper completely."
    printf "    Are you sure? [y/N] "
    read -r answer
    if [[ "$(to_lower "$answer")" != "y" ]] && [[ "$(to_lower "$answer")" != "yes" ]]; then
        info "Uninstall cancelled."
        exit 0
    fi

    step "Stopping and disabling service..."
    systemctl stop oci-helper 2>/dev/null || true
    systemctl disable oci-helper 2>/dev/null || true
    rm -f "$SERVICE_FILE"
    systemctl daemon-reload 2>/dev/null || true

    step "Removing binary..."
    rm -f "${INSTALL_DIR}/${BINARY_NAME}"

    step "Removing Docker container and image..."
    if command -v docker &>/dev/null; then
        docker stop oci-helper 2>/dev/null || true
        docker rm oci-helper 2>/dev/null || true
        docker rmi "${IMAGE}:${VERSION}" 2>/dev/null || true
    fi

    step "Removing env file..."
    rm -f "$ENV_FILE"

    step "Removing data directory: ${APP_DIR}..."
    warn "Data directory ${APP_DIR} NOT removed (contains your database and keys)."
    warn "Remove it manually if desired: rm -rf ${APP_DIR}"

    info "Uninstall complete."
    exit 0
}

# ── Print summary ────────────────────────────────────────────────────────────
print_summary() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo ""
    info "${BOLD}oci-helper-go installed successfully!${NC}"
    echo ""
    echo "  ${BOLD}Access URL:${NC}  http://127.0.0.1:${PORT}"
    echo "  ${BOLD}Username:${NC}    ${USERNAME}"
    echo "  ${BOLD}Password:${NC}    stored in ${ENV_FILE} (mode 0600)"
    echo "  ${BOLD}Read cmd:${NC}    sudo grep '^OCI_PASSWORD=' ${ENV_FILE}"
    echo ""
    echo "  ${BOLD}Service:${NC}     systemctl status oci-helper"
    echo "  ${BOLD}Logs:${NC}       journalctl -u oci-helper -f"
    echo "  ${BOLD}Config:${NC}     ${ENV_FILE}"
    echo ""
    printf "${YELLOW}  Store your password safely! You will need it to log in.${NC}\n"
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
}

# ── Main ─────────────────────────────────────────────────────────────────────
main() {
    require_root

    echo ""
    printf "${BOLD}${CYAN}  oci-helper-go installer${NC}\n"
    echo ""

    if $DO_UNINSTALL; then
        uninstall
    fi

    detect_platform
    validate_inputs
    generate_password
    ensure_encryption_key

    # Determine installation mode
    if [[ -z "$MODE" ]]; then
        if detect_docker && [[ "$GOOS" == "linux" ]]; then
            MODE="docker"
            info "Docker detected — will install via Docker."
        else
            MODE="bare"
            if [[ "$GOOS" == "darwin" ]]; then
                info "macOS detected — will install bare-metal binary."
                warn "systemd is not available on macOS. Only the binary will be installed."
                warn "Run manually: ${INSTALL_DIR}/${BINARY_NAME}"
                warn "Or set up a launchd service manually."
            else
                info "Docker not available — will install bare-metal binary."
            fi
        fi
    fi

    check_existing
    stop_existing

    case "$MODE" in
        docker)
            if [[ "$GOOS" != "linux" ]]; then
                error "Docker mode is only supported on Linux."
                exit 1
            fi
            install_docker
            ;;
        bare)
            if [[ "$GOOS" == "darwin" ]]; then
                SKIP_SYSTEMD=true
                install_bare
                echo ""
                echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
                echo ""
                info "${BOLD}oci-helper-go installed successfully!${NC}"
                echo ""
                echo "  ${BOLD}Binary:${NC}  ${INSTALL_DIR}/${BINARY_NAME}"
                echo "  ${BOLD}Config:${NC}  ${ENV_FILE}"
                echo ""
                echo "  ${BOLD}Run it:${NC}"
                echo "    set -a && source ${ENV_FILE} && set +a && ${INSTALL_DIR}/${BINARY_NAME}"
                echo ""
                echo "  ${BOLD}Access URL:${NC}  http://127.0.0.1:${PORT}"
                echo "  ${BOLD}Username:${NC}    ${USERNAME}"
                echo "  ${BOLD}Password:${NC}    stored in ${ENV_FILE} (mode 0600)"
                echo ""
                echo "  To create a launchd service, see:"
                echo "  https://github.com/viogus/oci-helper-go"
                echo ""
                echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
                exit 0
            fi
            install_bare
            ;;
    esac

    print_summary
}

main "$@"
