#!/usr/bin/env bash
# This script checks the prerequisites for building Arbitrum Nitro locally.

# Color codes
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m' # No Color

# A submodule has its own go.mod and git state, so every check reads the Nitro
# root instead of the directory the script was run from.
cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1

# read_pin <variable> <repo-relative file> <sed expression yielding the version>
# Each pin is read from the file that owns it, so this script can't drift from
# the build. The script exits on an unreadable pin, because every check against
# it would either fail or pass for the wrong reason.
read_pin() {
    local version
    if [[ ! -f "$2" ]]; then
        echo -e "${RED}Cannot find $2 in $PWD.${NC}" >&2
        exit 1
    fi
    version=$(sed -n "$3" "$2" | head -n 1)
    if [[ -z "$version" ]]; then
        echo -e "${RED}Cannot read the version pinned in $2.${NC}" >&2
        exit 1
    fi
    printf -v "$1" '%s' "$version"
}

# ShellCheck can't see the assignments read_pin makes through printf -v.
declare go_version_needed rust_version_needed rust_targets_needed node_version_needed
read_pin go_version_needed go.mod 's/^go[[:space:]][[:space:]]*\([0-9][0-9.]*\).*/\1/p'
read_pin rust_version_needed rust-toolchain.toml 's/^channel[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p'
read_pin rust_targets_needed rust-toolchain.toml 's/^targets[[:space:]]*=[[:space:]]*\[\(.*\)\].*/\1/p'
read_pin node_version_needed .nvmrc 's/^[[:space:]]*v\{0,1\}\([0-9][0-9]*\).*/v\1/p'
forge_version_needed=$(scripts/read-version.sh FOUNDRY_VERSION) || exit 1

# Documentation link for installation instructions
INSTALLATION_DOCS_URL="Refer to https://docs.arbitrum.io/run-arbitrum-node/nitro/build-nitro-locally for installation."

# Function to check if a command exists
command_exists() {
    command -v "$1" >/dev/null 2>&1
}

# compare_versions <needed> <installed> [min|exact]
# - needed may be major.minor OR major.minor.patch
# - mode=min  : installed >= needed
# - mode=exact: installed == needed
compare_versions() {
  local n="$1" i="$2" mode="${3:-min}"

  # If installed has no patch, append .0
  [[ "$i" =~ ^[0-9]+\.[0-9]+$ ]] && i="${i}.0"

  IFS='.' read -r iM iN iP <<<"$i"

  if [[ "$n" == *.*.* ]]; then
    IFS='.' read -r nM nN nP <<<"$n"
    if [[ "$mode" == "exact" ]]; then
      (( iM==nM && iN==nN && iP==nP ))
    else
      (( iM>nM )) || { (( iM==nM && iN>nN )); } || { (( iM==nM && iN==nN && iP>=nP )); }
    fi
  else
    IFS='.' read -r nM nN <<<"$n"
    if [[ "$mode" == "exact" ]]; then
      (( iM==nM && iN==nN ))
    else
      (( iM>nM )) || { (( iM==nM && iN>=nN )); }
    fi
  fi
}

EXIT_CODE=0

# Detect operating system
OS=$(uname -s)
echo -e "${BLUE}Detected OS: $OS${NC}"

# Check Docker Installation
if ! command_exists docker; then
    echo -e "${RED}Docker is not installed.${NC}"
    EXIT_CODE=1
    docker_skip_reason="Docker is not installed."
else
    echo -e "${GREEN}Docker is installed.${NC}"

    # Check if the Docker service is reachable. `docker info` asks the daemon
    # rather than looking for a process, so it holds for rootless Docker and for
    # the VM-backed runtimes on macOS, neither of which runs a local `dockerd`.
    if docker_error=$(docker info 2>&1 >/dev/null); then
        echo -e "${GREEN}Docker service is running.${NC}"
    else
        if [[ "$OS" == "Darwin" ]]; then
            start_hint="Ensure Docker Desktop is started."
        else
            start_hint="Start it with: sudo service docker start"
        fi
        echo -e "${RED}Docker is installed but the daemon is not reachable. $start_hint${NC}"
        echo -e "${RED}docker info reported: $(head -n 1 <<<"$docker_error")${NC}"
        EXIT_CODE=1
        docker_skip_reason="the Docker daemon is not reachable."
    fi
fi

# Check the version tag
VERSION_TAG=$(git tag --points-at HEAD | sed '/-/!s/$/_/' | sort -rV | sed 's/_$//' | head -n 1 | grep ^ || git show -s --pretty=%D | sed 's/, /\n/g' | grep -v '^origin/' | grep -v '^grafted\|HEAD\|master\|main$' || echo "")
if [[ -z "${VERSION_TAG}" ]]; then
    echo -e "${YELLOW}Untagged version of Nitro checked out, may not be fully tested.${NC}"
else
    echo -e "${GREEN}You are on Nitro version tag: $VERSION_TAG${NC}"
fi

# Check if submodules are properly initialized and updated. An empty listing
# would otherwise pass the grep below, so a git failure has to be caught first.
if ! submodule_status=$(git submodule status 2>&1); then
    echo -e "${RED}Cannot read the submodule status: $submodule_status${NC}"
    EXIT_CODE=1
elif grep -qE '^[-+U]' <<<"$submodule_status"; then
    echo -e "${YELLOW}Submodules are not properly initialized or updated. Run: git submodule update --init --recursive${NC}"
    EXIT_CODE=1
else
    echo -e "${GREEN}All submodules are properly initialized and up to date.${NC}"
fi

# Check if Nitro Docker Image is built
if [[ -n "${docker_skip_reason:-}" ]]; then
    echo -e "${YELLOW}Cannot tell whether the Nitro Docker image is built: $docker_skip_reason${NC}"
elif docker images --format '{{.Repository}}' | grep -q "nitro-node"; then
    echo -e "${GREEN}Nitro Docker image is built.${NC}"
else
    echo -e "${YELLOW}Nitro Docker image is not built. Build it using: docker build . --tag nitro-node${NC}"
fi

# Check prerequisites for building binaries
prerequisites=(git go cargo cbindgen rustup jq clang make cmake npm wasm2wat wat2wasm wasm-ld yarn gotestsum stdbuf python3)

# display_name is the package to install, which is not always the name of the
# binary being probed for.
for pkg in "${prerequisites[@]}"; do
    case "$pkg" in
        make) display_name="build-essential" ;;
        wasm2wat | wat2wasm) display_name="wabt" ;;
        clang) display_name="llvm" ;;
        wasm-ld) display_name="lld" ;;
        stdbuf) display_name="coreutils" ;;
        *) display_name="$pkg" ;;
    esac

    if command_exists "$pkg"; then
        echo -e "${GREEN}$pkg is installed.${NC}"
    else
        echo -e "${RED}$pkg is not installed. Please install $display_name.${NC}"
        EXIT_CODE=1
    fi
done

# Check Node.js version
if command_exists node; then
    NODE_INSTALLED_VERSION=$(node -v | cut -d. -f1)
    if [[ "$NODE_INSTALLED_VERSION" == "$node_version_needed" ]]; then
        echo -e "${GREEN}Node.js version $node_version_needed is installed.${NC}"
    else
        echo -e "${RED}Node.js version $node_version_needed not installed.${NC}"
        EXIT_CODE=1
    fi
else
    echo -e "${RED}Node.js not installed.${NC}"
    EXIT_CODE=1
fi

# Check Rust version
if command_exists rustc; then
    RUST_INSTALLED_VERSION=$(rustc --version | awk '{print $2}')
    if [[ "$RUST_INSTALLED_VERSION" == "$rust_version_needed" ]]; then
        echo -e "${GREEN}Rust version $rust_version_needed is installed.${NC}"
    else
        echo -e "${RED}Rust version $rust_version_needed is not installed.${NC}"
        EXIT_CODE=1
    fi
else
    echo -e "${RED}Rust not installed.${NC}"
    EXIT_CODE=1
fi

# Check the Rust cross-compilation targets. build-replay-env runs
# `cargo build --target wasm32-wasip1` and `--target wasm32-unknown-unknown`,
# and only rustup can supply those standard libraries — a distribution rustc
# has no way to add them.
if command_exists rustup; then
    rust_targets_installed=$(rustup target list --installed)
    for target in ${rust_targets_needed//[\",]/ }; do
        if grep -qxF "$target" <<<"$rust_targets_installed"; then
            echo -e "${GREEN}Rust target $target is installed.${NC}"
        else
            echo -e "${RED}Rust target $target is not installed. Run: rustup target add $target${NC}"
            EXIT_CODE=1
        fi
    done
fi

# Check Go version
if command_exists go; then
    GO_INSTALLED_VERSION=$(go version | awk '{print $3}' | sed 's/go//')
    if compare_versions "$go_version_needed" "$GO_INSTALLED_VERSION" "min"; then
        echo -e "${GREEN}Go version $go_version_needed is installed.${NC}"
    else
        echo -e "${RED}Go version $go_version_needed not installed.${NC}"
        EXIT_CODE=1
    fi
else
    echo -e "${RED}Go not installed.${NC}"
    EXIT_CODE=1
fi

# Check Foundry / forge installation and version compatibility
forge_install_cmd="Run: foundryup -i $forge_version_needed"
if ! command_exists forge; then
    echo -e "${RED}forge is not installed. $forge_install_cmd${NC}"
    EXIT_CODE=1
else
    FORGE_INSTALLED_VERSION=$(forge --version 2>/dev/null | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -n 1)
    if [[ -z "$FORGE_INSTALLED_VERSION" ]]; then
        echo -e "${RED}Could not parse forge version from \`forge --version\`.${NC}"
        EXIT_CODE=1
    elif compare_versions "$forge_version_needed" "$FORGE_INSTALLED_VERSION" "exact"; then
        echo -e "${GREEN}forge version $FORGE_INSTALLED_VERSION is installed.${NC}"
    else
        echo -e "${RED}forge version $FORGE_INSTALLED_VERSION is not compatible. Version $forge_version_needed is required. $forge_install_cmd${NC}"
        EXIT_CODE=1
    fi
fi

if [ $EXIT_CODE != 0 ]; then
    echo -e "${RED}One or more dependencies missing. $INSTALLATION_DOCS_URL${NC}"
else
    echo -e "${BLUE}Build readiness check passed.${NC}"
fi

exit $EXIT_CODE
