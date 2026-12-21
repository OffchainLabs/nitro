FROM debian:bookworm-slim AS brotli-wasm-builder
WORKDIR /workspace
RUN apt-get update && \
    apt-get install -y cmake make git lbzip2 python3 xz-utils && \
    git clone --depth 1 --branch 3.1.46 https://github.com/emscripten-core/emsdk.git && \
    test "$(git -C emsdk rev-parse HEAD)" = "93360d3670018769b424e4e8f1d3d9b26d32c977" && \
    cd emsdk && \
    ./emsdk install 3.1.7 && \
    ./emsdk activate 3.1.7
COPY scripts/build-brotli.sh scripts/
COPY brotli brotli
RUN cd emsdk && . ./emsdk_env.sh && cd .. && ./scripts/build-brotli.sh -w -t /workspace/install/

FROM scratch AS brotli-wasm-export
COPY --from=brotli-wasm-builder /workspace/install/ /

FROM debian:bookworm-slim AS brotli-library-builder
WORKDIR /workspace
COPY scripts/build-brotli.sh scripts/
COPY brotli brotli
RUN apt-get update && \
    apt-get install -y cmake make gcc git && \
    ./scripts/build-brotli.sh -l -t /workspace/install/

FROM scratch AS brotli-library-export
COPY --from=brotli-library-builder /workspace/install/ /

FROM node:24.4.1-bookworm-slim AS contracts-builder
RUN apt-get update && \
    apt-get install -y git python3 make g++ curl
ENV PATH="/root/.foundry/bin:${PATH}"
COPY versions.env /versions/
COPY scripts/read-version.sh /versions/scripts/
RUN FOUNDRY_VERSION=$(/versions/scripts/read-version.sh FOUNDRY_VERSION) && \
    arch=$(dpkg --print-architecture) && \
    foundry_sha256=$(/versions/scripts/read-version.sh "FOUNDRY_SHA256_$(echo "$arch" | tr a-z A-Z)") && \
    tarball=foundry_v${FOUNDRY_VERSION}_linux_${arch}.tar.gz && \
    curl --proto '=https' --tlsv1.2 -fsSL --retry 3 -o "/tmp/$tarball" \
      "https://github.com/foundry-rs/foundry/releases/download/v${FOUNDRY_VERSION}/$tarball" && \
    echo "${foundry_sha256}  /tmp/$tarball" | sha256sum -c - && \
    mkdir -p /root/.foundry/bin && \
    tar -xzf "/tmp/$tarball" -C /root/.foundry/bin && \
    rm "/tmp/$tarball"
WORKDIR /workspace
COPY contracts-legacy/package.json contracts-legacy/yarn.lock contracts-legacy/
RUN cd contracts-legacy && yarn install
COPY contracts/package.json contracts/yarn.lock contracts/
RUN cd contracts && yarn install
COPY contracts-mel0/package.json contracts-mel0/yarn.lock contracts-mel0/
RUN cd contracts-mel0 && yarn install
COPY contracts-legacy contracts-legacy/
COPY contracts-local contracts-local/
COPY contracts contracts/
COPY contracts-mel0 contracts-mel0/
COPY safe-smart-account safe-smart-account/
RUN cd safe-smart-account && npm install
COPY scripts/npm-ci-bounded.sh scripts/
COPY solgen/generations.json solgen/
COPY Makefile .
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 make build-solidity

FROM debian:bookworm-slim AS go-version
COPY go.mod ./
RUN awk '/^go /{g="go"$2} /^toolchain /{t=$2} END{print (t ? t : g)}' go.mod > /go-version

# Copying only the version file keeps the download cached until the toolchain changes,
# rather than on every go.mod edit.
FROM debian:bookworm-slim AS go-installer
RUN apt-get update && apt-get install -y curl ca-certificates
COPY --from=go-version /go-version /go-version
RUN curl -fL --retry 3 https://golang.org/dl/$(cat /go-version).linux-$(dpkg --print-architecture).tar.gz | tar -C /usr/local -xzf -

FROM debian:bookworm-20231218 AS wasm-base
WORKDIR /workspace
RUN apt-get update && apt-get install -y curl build-essential=12.9

FROM wasm-base AS wasm-libs-builder
	# clang / lld used by soft-float wasm
RUN apt-get update && \
    apt-get install -y clang=1:14.0-55.7~deb12u1 lld=1:14.0-55.7~deb12u1 wabt
COPY rust-toolchain.toml ./
RUN curl --proto '=https' --tlsv1.2 -sSf --retry 3 https://sh.rustup.rs | sh -s -- -y --default-toolchain none && \
    . ~/.cargo/env && rustup toolchain install && rustup target add x86_64-unknown-linux-gnu
COPY ./Makefile ./
COPY Cargo.* ./
COPY crates/ crates/
COPY bin/ bin/
COPY genesis/ genesis/
COPY brotli brotli
COPY scripts/build-brotli.sh scripts/
COPY scripts/remove_reference_types.sh scripts/
COPY --from=brotli-wasm-export / target/
RUN apt-get update && apt-get install -y cmake
RUN . ~/.cargo/env && NITRO_BUILD_IGNORE_TIMESTAMPS=1 RUSTFLAGS='-C symbol-mangling-version=v0' make build-wasm-libs

FROM scratch AS wasm-libs-export
COPY --from=wasm-libs-builder /workspace/ /

FROM wasm-base AS wasm-bin-builder
RUN apt update && apt install -y wabt
COPY --from=go-installer /usr/local/go /usr/local/go
COPY ./Makefile ./go.mod ./go.sum ./
COPY ./arbcompress ./arbcompress
COPY ./arbos ./arbos
COPY ./arbstate ./arbstate
COPY ./arbutil ./arbutil
COPY ./gethhook ./gethhook
COPY ./blsSignatures ./blsSignatures
COPY ./cmd/chaininfo ./cmd/chaininfo
COPY ./cmd/replay ./cmd/replay
COPY ./daprovider ./daprovider
COPY ./daprovider/anytrust/util ./daprovider/anytrust/util
COPY ./daprovider/anytrust/tree ./daprovider/anytrust/tree
COPY ./precompiles ./precompiles
COPY ./statetransfer ./statetransfer
COPY ./util ./util
COPY ./wavmio ./wavmio
COPY ./zeroheavy ./zeroheavy
COPY ./contracts-legacy/package.json ./contracts-legacy/yarn.lock ./contracts-legacy/
COPY ./contracts-legacy/src/precompiles/ ./contracts-legacy/src/precompiles/
COPY ./contracts-local/src/precompiles/ ./contracts-local/src/precompiles/
COPY ./contracts-local/lib/ ./contracts-local/lib/
COPY ./contracts/package.json ./contracts/yarn.lock ./contracts/
COPY ./safe-smart-account ./safe-smart-account
COPY ./solgen/gen.go ./solgen/generations.json ./solgen/
COPY ./go-ethereum ./go-ethereum
COPY scripts/remove_reference_types.sh scripts/
COPY --from=brotli-wasm-export / target/
COPY --from=contracts-builder workspace/contracts-local/out/precompiles/ contracts-local/out/precompiles/
COPY --from=contracts-builder workspace/contracts/build/contracts/src/ contracts/build/contracts/src/
COPY --from=contracts-builder workspace/contracts-mel0/build/contracts/src/ contracts-mel0/build/contracts/src/
COPY --from=contracts-builder workspace/contracts/node_modules/@offchainlabs/upgrade-executor/build/contracts/src/UpgradeExecutor.sol/UpgradeExecutor.json contracts/
COPY --from=contracts-builder workspace/contracts-legacy/build/contracts/src/precompiles/ contracts-legacy/build/contracts/src/precompiles/
COPY --from=contracts-builder workspace/.make/ .make/
RUN PATH="$PATH:/usr/local/go/bin" NITRO_BUILD_IGNORE_TIMESTAMPS=1 make build-wasm-bin

# rust-toolchain.toml picks the Rust toolchain. A rust: tag at any other version
# makes rustup download a second toolchain.
FROM rust:1.99.1-slim-bookworm AS prover-header-builder
WORKDIR /workspace
COPY rust-toolchain.toml ./
RUN rustup toolchain install
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get install -y make clang wabt
COPY versions.env /versions/
COPY scripts/read-version.sh /versions/scripts/
RUN CBINDGEN_VERSION=$(/versions/scripts/read-version.sh CBINDGEN_VERSION) && \
    cargo install --force cbindgen --version "$CBINDGEN_VERSION"
COPY Cargo.* ./
COPY ./Makefile ./
COPY crates/ crates/
COPY bin/ bin/
COPY genesis/ genesis/
COPY --from=brotli-wasm-export / target/
COPY scripts/build-brotli.sh scripts/
COPY brotli brotli
RUN apt-get update && apt-get install -y cmake
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 make build-prover-header

FROM scratch AS prover-header-export
COPY --from=prover-header-builder /workspace/target/include/ /include/

FROM rust:1.99.1-slim-bookworm AS prover-builder
WORKDIR /workspace
COPY rust-toolchain.toml ./
RUN rustup toolchain install
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get install -y make wget gpg software-properties-common zlib1g-dev libstdc++-12-dev wabt
RUN wget -O - https://apt.llvm.org/llvm-snapshot.gpg.key | apt-key add - && \
    add-apt-repository 'deb http://apt.llvm.org/bookworm/ llvm-toolchain-bookworm-15 main' && \
    apt-get update && \
    apt-get install -y llvm-15-dev libclang-common-15-dev
COPY --from=brotli-library-export / target/
COPY Cargo.* ./
COPY crates/ crates/
COPY bin/ bin/
COPY genesis/ genesis/
COPY ./Makefile ./
COPY --from=brotli-wasm-export / target/
COPY scripts/build-brotli.sh scripts/
COPY brotli brotli
RUN touch -a -m crates/prover/src/lib.rs
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 make build-prover-lib
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 make build-prover-bin
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 make build-jit
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 make build-validation-server

FROM scratch AS prover-export
COPY --from=prover-builder /workspace/target/bin/ /bin/
COPY --from=prover-builder /workspace/target/lib/ /lib/
COPY --from=prover-builder /workspace/target/include/ /include/
COPY --from=prover-builder /workspace/target/lib-wasm/ /lib-wasm/
COPY --from=prover-builder /workspace/target/machines/ /machines/

FROM debian:bookworm-slim AS module-root-calc
WORKDIR /workspace
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get install -y wabt make
COPY --from=prover-export / target/
COPY --from=wasm-bin-builder /workspace/target/ target/
COPY --from=wasm-bin-builder /workspace/.make/ .make/
COPY --from=wasm-libs-builder /workspace/target/machines/ target/machines/
COPY --from=wasm-libs-builder /workspace/crates/prover/ crates/prover/
COPY --from=wasm-libs-builder /workspace/crates/tools/wasmer/ crates/tools/wasmer/
COPY --from=wasm-libs-builder /workspace/crates/wasm-libraries/ crates/wasm-libraries/
COPY --from=wasm-libs-builder /workspace/crates/arbutil crates/arbutil
COPY --from=wasm-libs-builder /workspace/crates/brotli crates/brotli
COPY --from=wasm-libs-builder /workspace/crates/caller-env crates/caller-env
COPY --from=wasm-libs-builder /workspace/.make/ .make/
COPY ./Makefile ./
COPY ./solgen ./solgen
COPY ./contracts-legacy ./contracts-legacy
COPY ./contracts-local ./contracts-local
COPY ./safe-smart-account ./safe-smart-account
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 make build-replay-env

FROM debian:bookworm-slim AS machine-versions
RUN apt-get update && apt-get install -y unzip wget curl jq
WORKDIR /workspace/machines
# Download WAVM machines
COPY ./scripts/download-machine.sh .
#RUN ./download-machine.sh consensus-v1-rc1 0xbb9d58e9527566138b682f3a207c0976d5359837f6e330f4017434cca983ff41
#RUN ./download-machine.sh consensus-v2.1 0x9d68e40c47e3b87a8a7e6368cc52915720a6484bb2f47ceabad7e573e3a11232
#RUN ./download-machine.sh consensus-v3 0x53c288a0ca7100c0f2db8ab19508763a51c7fd1be125d376d940a65378acaee7
#RUN ./download-machine.sh consensus-v3.1 0x588762be2f364be15d323df2aa60ffff60f2b14103b34823b6f7319acd1ae7a3
#RUN ./download-machine.sh consensus-v3.2 0xcfba6a883c50a1b4475ab909600fa88fc9cceed9e3ff6f43dccd2d27f6bd57cf
#RUN ./download-machine.sh consensus-v4 0xa24ccdb052d92c5847e8ea3ce722442358db4b00985a9ee737c4e601b6ed9876
#RUN ./download-machine.sh consensus-v5 0x1e09e6d9e35b93f33ed22b2bc8dc10bbcf63fdde5e8a1fb8cc1bcd1a52f14bd0
#RUN ./download-machine.sh consensus-v6 0x3848eff5e0356faf1fc9cafecb789584c5e7f4f8f817694d842ada96613d8bab
#RUN ./download-machine.sh consensus-v7 0x53dd4b9a3d807a8cbb4d58fbfc6a0857c3846d46956848cae0a1cc7eca2bb5a8
#RUN ./download-machine.sh consensus-v7.1 0x2b20e1490d1b06299b222f3239b0ae07e750d8f3b4dedd19f500a815c1548bbc
#RUN ./download-machine.sh consensus-v9 0xd1842bfbe047322b3f3b3635b5fe62eb611557784d17ac1d2b1ce9c170af6544
#RUN ./download-machine.sh consensus-v10 0x6b94a7fc388fd8ef3def759297828dc311761e88d8179c7ee8d3887dc554f3c3
#RUN ./download-machine.sh consensus-v10.1 0xda4e3ad5e7feacb817c21c8d0220da7650fe9051ece68a3f0b1c5d38bbb27b21
#RUN ./download-machine.sh consensus-v10.2 0x0754e09320c381566cc0449904c377a52bd34a6b9404432e80afd573b67f7b17
#RUN ./download-machine.sh consensus-v10.3 0xf559b6d4fa869472dabce70fe1c15221bdda837533dfd891916836975b434dec
#RUN ./download-machine.sh consensus-v11 0xf4389b835497a910d7ba3ebfb77aa93da985634f3c052de1290360635be40c4a
#RUN ./download-machine.sh consensus-v11.1 0x68e4fe5023f792d4ef584796c84d710303a5e12ea02d6e37e2b5e9c4332507c4
#RUN ./download-machine.sh consensus-v20 0x8b104a2e80ac6165dc58b9048de12f301d70b02a0ab51396c22b4b4b802a16a4
#RUN ./download-machine.sh consensus-v30 0xb0de9cb89e4d944ae6023a3b62276e54804c242fd8c4c2d8e6cc4450f5fa8b1b && true
#RUN ./download-machine.sh consensus-v31 0x260f5fa5c3176a856893642e149cf128b5a8de9f828afec8d11184415dd8dc69
#RUN ./download-machine.sh consensus-v32 0x184884e1eb9fefdc158f6c8ac912bb183bf3cf83f0090317e0bc4ac5860baa39
#RUN ./download-machine.sh consensus-v40 0xdb698a2576298f25448bc092e52cf13b1e24141c997135d70f217d674bbeb69a
#RUN ./download-machine.sh consensus-v41 0xa18d6266cef250802c3cb2bfefe947ea1aa9a32dd30a8d1dfc4568a8714d3a7a
RUN ./download-machine.sh consensus-v50 0x2c54f6e9e378ba320ed9c713a1d9f067a572b1437e4f1c40b1a915d3066c04f2
RUN ./download-machine.sh consensus-v51 0x8a7513bf7bb3e3db04b0d982d0e973bcf57bf8b88aef7c6d03dba3a81a56a499
RUN ./download-machine.sh consensus-v51.1 0xc2c02df561d4afaf9a1d6785f70098ec3874765c638e3cb6dbe8d3c83333e14c
RUN ./download-machine.sh consensus-v61 0xc10cd7ec6acaf1c441a3f6bd0900ad20f15855ba775a96f1939118cbc629dc97

# Factored out of node-builder so the stripped variant doesn't depend on it.
FROM buildpack-deps:bookworm-scm AS node-builder-base
WORKDIR /workspace
COPY --from=go-installer /usr/local/go /usr/local/go
ENV PATH="/usr/local/go/bin:$PATH"
ARG tag=""
ARG branch=""
ARG commit=""
ARG datetime=""
ARG modified=""
ENV NITRO_TAG=$tag
ENV NITRO_BRANCH=$branch
ENV NITRO_COMMIT=$commit
ENV NITRO_DATETIME=$datetime
ENV NITRO_MODIFIED=$modified
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get install -y --no-install-recommends g++ gcc libc6-dev make pkg-config wabt
COPY go.mod go.sum ./
COPY go-ethereum/go.mod go-ethereum/go.sum go-ethereum/
RUN go mod download
COPY . ./
COPY --from=contracts-builder workspace/contracts/build/ contracts/build/
COPY --from=contracts-builder workspace/contracts/out/ contracts/out/
COPY --from=contracts-builder workspace/contracts-mel0/build/ contracts-mel0/build/
COPY --from=contracts-builder workspace/contracts-mel0/out/ contracts-mel0/out/
# Must come from the current generation named in solgen/generations.json
COPY --from=contracts-builder workspace/contracts/node_modules/@offchainlabs/upgrade-executor/build/contracts/src/UpgradeExecutor.sol/UpgradeExecutor.json contracts/node_modules/@offchainlabs/upgrade-executor/build/contracts/src/UpgradeExecutor.sol/
COPY --from=contracts-builder workspace/contracts-legacy/build/ contracts-legacy/build/
COPY --from=contracts-builder workspace/contracts-legacy/out/ contracts-legacy/out/
COPY --from=contracts-builder workspace/contracts-local/out/ contracts-local/out/
COPY --from=contracts-builder workspace/safe-smart-account/build/ safe-smart-account/build/
COPY --from=contracts-builder workspace/.make/ .make/
COPY --from=prover-header-export / target/
COPY --from=brotli-library-export / target/
RUN mkdir -p target/bin
COPY .nitro-tag.txt /nitro-tag.txt

FROM node-builder-base AS node-builder
COPY --from=prover-export / target/
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 make build

FROM node-builder AS fuzz-builder
RUN mkdir fuzzers/
RUN ./scripts/fuzz.bash --build --binary-path /workspace/fuzzers/

FROM debian:bookworm-slim AS nitro-fuzzer
COPY --from=fuzz-builder /workspace/fuzzers/*.fuzz /usr/local/bin/
COPY ./scripts/fuzz.bash /usr/local/bin
RUN mkdir /fuzzcache
ENTRYPOINT [ "/usr/local/bin/fuzz.bash", "FuzzStateTransition", "--binary-path", "/usr/local/bin/", "--fuzzcache-path", "/fuzzcache" ]

# Factored out of nitro-node-slim so the stripped variant can share layers.
FROM debian:bookworm-slim AS nitro-node-slim-base
WORKDIR /home/user
USER root
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get install -y --no-install-recommends \
    ca-certificates \
    wabt \
    sysstat && \
    /usr/sbin/update-ca-certificates && \
    useradd -s /bin/bash user && \
    mkdir -p /home/user/l1keystore && \
    mkdir -p /home/user/.arbitrum/local/nitro && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/* /usr/share/doc/* /var/cache/ldconfig/aux-cache /usr/lib/python3.9/__pycache__/ /usr/lib/python3.9/*/__pycache__/ /var/log/* && \
    echo 'precedence ::ffff:0:0/96  100' >> /etc/gai.conf
COPY ./scripts/convert-databases.bash /usr/local/bin/
COPY --from=machine-versions /workspace/machines /home/user/target/machines
COPY ./scripts/validate-wasm-module-root.sh .
RUN chown -R user:user /home/user && \
    chmod -R 555 /home/user/target/machines
USER user
WORKDIR /home/user/
ENTRYPOINT [ "/usr/local/bin/nitro" ]

FROM nitro-node-slim-base AS nitro-node-slim
USER root
COPY --from=node-builder /workspace/target/bin/nitro                    /usr/local/bin/
COPY --from=node-builder /workspace/target/bin/relay                    /usr/local/bin/
COPY --from=node-builder /workspace/target/bin/nitro-val                /usr/local/bin/
COPY --from=node-builder /workspace/target/bin/seq-coordinator-manager  /usr/local/bin/
COPY --from=node-builder /workspace/target/bin/prover                   /usr/local/bin/
COPY --from=node-builder /workspace/target/bin/dbconv                   /usr/local/bin/
RUN ./validate-wasm-module-root.sh /home/user/target/machines /usr/local/bin/prover && \
    nitro --version
USER user


FROM offchainlabs/nitro-node:v3.7.6-c0fe95e AS nitro-legacy

# Factored out of nitro-node so the stripped variant can share layers.
FROM nitro-node-slim-base AS nitro-node-full-base
USER root
COPY --from=contracts-builder /workspace/contracts/       /contracts/
COPY --from=contracts-builder /workspace/contracts-local/ /contracts-local/
COPY --from=nitro-legacy      /home/user/target/machines  /home/user/nitro-legacy/machines
RUN rm -rf /workspace/target/legacy-machines/latest
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get install -y --no-install-recommends \
    curl procps jq rsync \
    node-ws vim-tiny python3 \
    dnsutils && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/* /usr/share/doc/* /var/cache/ldconfig/aux-cache /usr/lib/python3.9/__pycache__/ /usr/lib/python3.9/*/__pycache__/ /var/log/*
ENTRYPOINT [ "/usr/local/bin/nitro", "--validation.wasm.allowed-wasm-module-roots", "/home/user/nitro-legacy/machines,/home/user/target/machines" ]
USER user

FROM nitro-node-full-base AS nitro-node
USER root
COPY --from=node-builder  /workspace/target/bin/nitro                    /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/relay                    /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/nitro-val                /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/seq-coordinator-manager  /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/prover                   /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/dbconv                   /usr/local/bin/
COPY --from=prover-export /bin/jit                                       /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/anytrustserver           /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/anytrusttool             /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/daprovider               /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/autonomous-auctioneer    /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/bidder-client            /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/blobtool                 /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/el-proxy                 /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/filtering-report         /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/genesis-generator        /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/transaction-filterer     /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/validator                /usr/local/bin/
RUN ./validate-wasm-module-root.sh /home/user/target/machines /usr/local/bin/prover && \
    nitro --version
USER user

# The nitro-node-rust-validator runs a single Rust validation server that handles all WASM module roots.
FROM nitro-node AS nitro-node-rust-validator
USER root
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get install -y --no-install-recommends xxd curl netcat-traditional && \
    rm -rf /var/lib/apt/lists/* /usr/share/doc/* /var/cache/ldconfig/aux-cache /usr/lib/python3.9/__pycache__/ /usr/lib/python3.9/*/__pycache__/ /var/log/*
COPY --from=prover-export /bin/validator /usr/local/bin/
COPY scripts/rust-val-entry.sh /usr/local/bin/
ENTRYPOINT [ "/usr/local/bin/rust-val-entry.sh" ]
USER user

# The nitro-node-validator is needed in case some modifications are needed in arbitrator or jit API.
# That was the case when enabling arbos30.
# We no longer support pre-arbos-30 wasmmoduleroots (newer wasmmoduleroots can execute old blocks)
# We keep the code (commented out), and the docker-target, for use in case such an update is needed again.
FROM nitro-node AS nitro-node-validator
USER root
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get install -y --no-install-recommends xxd netcat-traditional && \
    rm -rf /var/lib/apt/lists/* /usr/share/doc/* /var/cache/ldconfig/aux-cache /usr/lib/python3.9/__pycache__/ /usr/lib/python3.9/*/__pycache__/ /var/log/*
COPY scripts/split-val-entry.sh /usr/local/bin
ENTRYPOINT [ "/usr/local/bin/split-val-entry.sh" ]
USER user

FROM nitro-node-validator AS nitro-node-dev
USER root
# Copy in latest WASM module root
RUN rm -f /home/user/target/machines/latest
COPY --from=prover-export /bin/jit                                         /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/seq-coordinator-invalidate /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/mockexternalsigner        /usr/local/bin/
COPY --from=node-builder  /workspace/target/bin/stylus-raw-deploycode        /usr/local/bin/
COPY --from=module-root-calc /workspace/target/machines/latest/machine.v2.wavm.br /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/until-host-io-state.bin /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/module-root.txt /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/replay.wasm /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/arbcompress.wasm /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/arbcrypto.wasm /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/forward.wasm /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/host_io.wasm /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/program_exec.wasm /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/soft-float.wasm /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/user_host.wasm /home/user/target/machines/latest/
COPY --from=module-root-calc /workspace/target/machines/latest/wasi_stub.wasm /home/user/target/machines/latest/
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get install -y --no-install-recommends \
    sudo && \
    chmod -R 555 /home/user/target/machines && \
    adduser user sudo && \
    echo '%sudo ALL=(ALL) NOPASSWD:ALL' >> /etc/sudoers && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/* /usr/share/doc/* /var/cache/ldconfig/aux-cache /usr/lib/python3.9/__pycache__/ /usr/lib/python3.9/*/__pycache__/ /var/log/* && \
    nitro --version
USER user

# ---------------------------------------------------------------------------
# Stripped variants: same contents as nitro-node-slim / nitro-node but built
# with debug info and symbols removed:
#   Go:   -ldflags="-s -w" -trimpath      (STRIP=1 make flag)
#   Rust: [profile.stripped] in arbitrator/Cargo.toml (strip = symbols)
# ---------------------------------------------------------------------------

FROM rust:1.99.1-slim-bookworm AS prover-builder-stripped
WORKDIR /workspace
COPY rust-toolchain.toml ./
RUN rustup toolchain install
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get install -y make wget gpg software-properties-common zlib1g-dev libstdc++-12-dev wabt
RUN wget -O - https://apt.llvm.org/llvm-snapshot.gpg.key | apt-key add - && \
    add-apt-repository 'deb http://apt.llvm.org/bookworm/ llvm-toolchain-bookworm-15 main' && \
    apt-get update && \
    apt-get install -y llvm-15-dev libclang-common-15-dev
COPY --from=brotli-library-export / target/
COPY Cargo.* ./
COPY crates/ crates/
COPY bin/ bin/
COPY genesis/ genesis/
COPY ./Makefile ./
COPY --from=brotli-wasm-export / target/
COPY scripts/build-brotli.sh scripts/
COPY brotli brotli
RUN touch -a -m crates/prover/src/lib.rs
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 STRIP=1 make build-prover-lib
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 STRIP=1 make build-prover-bin
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 STRIP=1 make build-jit

FROM scratch AS prover-export-stripped
COPY --from=prover-builder-stripped /workspace/target/bin/ /bin/
COPY --from=prover-builder-stripped /workspace/target/lib/ /lib/
COPY --from=prover-builder-stripped /workspace/target/include/ /include/
COPY --from=prover-builder-stripped /workspace/target/lib-wasm/ /lib-wasm/
COPY --from=prover-builder-stripped /workspace/target/machines/ /machines/

FROM node-builder-base AS node-builder-stripped
COPY --from=prover-export-stripped / target/
RUN NITRO_BUILD_IGNORE_TIMESTAMPS=1 STRIP=1 make build

FROM nitro-node-slim-base AS nitro-node-slim-stripped
USER root
COPY --from=node-builder-stripped /workspace/target/bin/nitro                    /usr/local/bin/
COPY --from=node-builder-stripped /workspace/target/bin/relay                    /usr/local/bin/
COPY --from=node-builder-stripped /workspace/target/bin/nitro-val                /usr/local/bin/
COPY --from=node-builder-stripped /workspace/target/bin/seq-coordinator-manager  /usr/local/bin/
COPY --from=node-builder-stripped /workspace/target/bin/prover                   /usr/local/bin/
COPY --from=node-builder-stripped /workspace/target/bin/dbconv                   /usr/local/bin/
RUN ./validate-wasm-module-root.sh /home/user/target/machines /usr/local/bin/prover && \
    nitro --version
USER user

FROM nitro-node-full-base AS nitro-node-stripped
USER root
COPY --from=node-builder-stripped  /workspace/target/bin/nitro                    /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/relay                    /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/nitro-val                /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/seq-coordinator-manager  /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/prover                   /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/dbconv                   /usr/local/bin/
COPY --from=prover-export-stripped /bin/jit                                       /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/anytrustserver           /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/anytrusttool             /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/daprovider               /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/autonomous-auctioneer    /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/bidder-client            /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/blobtool                 /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/el-proxy                 /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/filtering-report         /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/genesis-generator        /usr/local/bin/
COPY --from=node-builder-stripped  /workspace/target/bin/transaction-filterer     /usr/local/bin/
RUN ./validate-wasm-module-root.sh /home/user/target/machines /usr/local/bin/prover && \
    nitro --version
USER user

FROM nitro-node AS nitro-node-default
# Just to ensure nitro-node is default

