### Internal
- CI: fetch submodules as blobless partial clones (`git submodule update --init --recursive --filter=blob:none`) in `init-submodules` and `scripts/ci-init-submodules.sh`, so jobs stop pulling full submodule history (go-ethereum et al.) from GitHub on every run. This is the largest remaining source of self-hosted-runner NAT egress; the pinned commit is all CI needs.
