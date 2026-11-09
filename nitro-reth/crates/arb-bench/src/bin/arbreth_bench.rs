// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! arbreth-bench CLI.

use std::{fs, num::NonZeroUsize, path::PathBuf};

use alloy_primitives::B256;
use arb_bench::{
    capture::synthetic::generate,
    compare::BenchComparison,
    corpus::manifest::{Manifest, MessageSource},
    metrics::RunResult,
    record::BenchRecord,
    report::{
        self,
        bench::{render_comparison, render_record},
        compare::{ComparisonReport, Verdict, compare},
        json::{read_json, write_json},
        markdown,
    },
    runner::{
        BenchRunner, RunnerConfig, Workload,
        abba::{AbbaConfig, AbbaResult, run_abba},
        bench::BenchConfig,
        in_process::InProcessRunner,
        subprocess::{SubprocessConfig, SubprocessRunner, install_interrupt_handler},
    },
    stage::{
        StageDefinitions, historical_replay::HistoricalReplayStage, synthetic::SyntheticStage,
    },
};
use clap::{ArgAction, Args, Parser, Subcommand, ValueEnum};
use eyre::{bail, eyre};
use tracing::info;
use tracing_subscriber::{EnvFilter, fmt};

#[derive(Parser, Debug)]
#[command(
    name = "arbreth-bench",
    version,
    about = "arbreth performance benchmarking harness"
)]
struct Cli {
    /// Log level (RUST_LOG style: e.g. `debug`, `arb_bench=info`).
    #[arg(long, global = true, default_value = "info")]
    log_level: String,

    #[command(subcommand)]
    command: Commands,
}

#[derive(Subcommand, Debug)]
enum Commands {
    /// Execute one or more manifests and emit results.
    Run(RunCommand),
    /// Compare baseline vs feature on the identical workload (within-run ABBA).
    Abba(AbbaCommand),
    /// Compare two saved RunResult JSONs (post-hoc trend tracking).
    Compare(CompareCommand),
    /// Run a manifest under the standard runner, suitable for `cargo flamegraph`.
    Profile(ProfileCommand),
    /// Run a manifest K times, each on a fresh `arb-reth`, and record the node's metrics.
    Bench(BenchCommand),
    /// Compare two bench records.
    BenchCompare(BenchCompareCommand),
}

#[derive(Parser, Debug)]
struct RunCommand {
    /// Manifest paths (or directories — discovered recursively).
    #[arg(num_args = 1..)]
    manifests: Vec<PathBuf>,
    /// Output directory (one JSON + one CSV per manifest).
    #[arg(long, default_value = "nitro-reth/bench/baselines/local")]
    out: PathBuf,
    /// Override the rolling-window size from the manifest.
    #[arg(long)]
    window: Option<usize>,
    /// Stop early on the first block-level error.
    #[arg(long, default_value_t = false)]
    abort_on_error: bool,
    /// Runner mode: `in-process` (default, fast, no real DB) or `subprocess`
    /// (spawn `arb-reth`, real MDBX + Stylus + flush).
    #[arg(long, value_enum, default_value_t = RunnerMode::InProcess)]
    mode: RunnerMode,
    /// Path to the `arb-reth` binary (subprocess mode only).
    #[arg(long, default_value = "target/release/arb-reth")]
    arbreth_binary: PathBuf,
    /// Genesis JSON (subprocess mode only).
    #[arg(long, default_value = "nitro-reth/genesis/arbitrum-sepolia.json")]
    genesis: PathBuf,
}

#[derive(Copy, Clone, Debug, ValueEnum)]
enum RunnerMode {
    InProcess,
    Subprocess,
}

#[derive(Parser, Debug)]
struct AbbaCommand {
    /// Manifest paths.
    #[arg(long = "manifests", num_args = 1.., value_delimiter = ' ')]
    manifests: Vec<PathBuf>,
    /// Use a named preset instead of supplying `--manifests`.
    #[arg(long, value_enum)]
    preset: Option<Preset>,
    /// Number of A-B-B-A iterations.
    #[arg(long, default_value_t = 3)]
    iterations: usize,
    /// Tolerance percent for the regression gate.
    #[arg(long, default_value_t = 5.0)]
    tolerance_pct: f64,
    /// Bootstrap iterations for the paired CI.
    #[arg(long, default_value_t = 10_000)]
    bootstrap_iters: usize,
    /// Output directory.
    #[arg(long, default_value = "nitro-reth/bench/baselines/abba")]
    out: PathBuf,
    /// Optional path used to record what we ran for CI artifacts.
    #[arg(long)]
    markdown_out: Option<PathBuf>,
    /// Exit non-zero if any manifest verdict is `Regression`. Off by
    /// default: single-run deltas on shared CI runners are too noisy to
    /// gate a workflow on; the verdict is still reported in the summary.
    #[arg(long, default_value_t = false)]
    fail_on_regression: bool,
    /// Baseline `arb-reth` binary. Requires `--feature-bin`.
    #[arg(long)]
    baseline_bin: Option<PathBuf>,
    /// Feature `arb-reth` binary. Requires `--baseline-bin`.
    #[arg(long)]
    feature_bin: Option<PathBuf>,
    /// Genesis JSON used by both subprocess runners.
    #[arg(long, default_value = "nitro-reth/genesis/arbitrum-sepolia.json")]
    genesis: PathBuf,
}

#[derive(Parser, Debug)]
struct CompareCommand {
    #[arg(long)]
    baseline: PathBuf,
    #[arg(long)]
    feature: PathBuf,
    #[arg(long)]
    out: Option<PathBuf>,
    #[arg(long, default_value_t = 5.0)]
    tolerance_pct: f64,
    #[arg(long, default_value_t = 10_000)]
    bootstrap_iters: usize,
    #[arg(long, default_value_t = 0xC0FF_EE12_3456_789A)]
    seed: u64,
}

#[derive(Parser, Debug)]
struct ProfileCommand {
    #[arg(long)]
    manifest: PathBuf,
    /// Override block count (helpful for short flamegraph runs).
    #[arg(long)]
    block_count_override: Option<usize>,
}

#[derive(Parser, Debug)]
struct BenchCommand {
    /// nitro-private commit the binaries were built from.
    #[arg(long)]
    commit: String,
    /// Machine configuration label, e.g. `i7ie-3xlarge`.
    #[arg(long)]
    setup: String,
    /// Synthetic manifest file or directory; repeatable.
    #[arg(long = "synthetic", required_unless_present = "HistoricalReplayArgs")]
    synthetic: Vec<PathBuf>,
    #[command(flatten)]
    historical_replay: Option<HistoricalReplayArgs>,
    #[arg(short = 'k', long, default_value_t = NonZeroUsize::MIN)]
    repetitions: NonZeroUsize,
    #[arg(long, default_value = "target/release/arb-reth")]
    arbreth_binary: PathBuf,
    #[arg(long, default_value = "nitro-reth/genesis/arbitrum-sepolia.json")]
    genesis: PathBuf,
    #[arg(long, default_value = "record.json")]
    out: PathBuf,
    #[arg(long)]
    report: Option<PathBuf>,
}

#[derive(Args, Debug)]
struct HistoricalReplayArgs {
    /// Chain to replay from a snapshot datadir; a consensus node must already be feeding it.
    #[arg(long = "historical-replay", required = false, requires_all = ["from", "count", "end_hash", "datadir"])]
    chain: String,
    /// Block to unwind the datadir to.
    #[arg(long, required = false, requires = "chain")]
    from: u64,
    /// Blocks to replay; the consensus node's sync-till-block must be `from + count`.
    #[arg(long, required = false, requires = "chain")]
    count: u64,
    /// Hash of block `from + count` on the chain.
    #[arg(long, required = false, requires = "chain")]
    end_hash: B256,
    #[arg(long, required = false, requires = "chain")]
    datadir: PathBuf,
}

#[derive(Parser, Debug)]
struct BenchCompareCommand {
    first: PathBuf,
    second: PathBuf,
    #[arg(long, default_value = "compare.json")]
    out: PathBuf,
    #[arg(long)]
    report: Option<PathBuf>,
    #[arg(long, num_args = 2, action = ArgAction::Set, default_values = ["a", "b"])]
    labels: Vec<String>,
}

#[derive(Copy, Clone, Debug, ValueEnum)]
enum Preset {
    /// PR-gate slice: 6 categories × short × default.
    PrGate,
    /// Local quickcheck: 3 categories × short.
    Local,
    /// Nightly: 9 × (short+medium).
    Nightly,
}

impl Preset {
    fn manifests(&self) -> Vec<PathBuf> {
        let root = PathBuf::from("nitro-reth/bench/corpus");
        let pick =
            |paths: &[&str]| -> Vec<PathBuf> { paths.iter().map(|p| root.join(p)).collect() };
        match self {
            Self::Local => pick(&[
                "synthetic/thousand-tx-block/short.json",
                "synthetic/max-calldata/short.json",
                "synthetic/precompile-fanout/short.json",
            ]),
            Self::PrGate => pick(&[
                "synthetic/thousand-tx-block/short.json",
                "synthetic/max-calldata/short.json",
                "synthetic/precompile-fanout/short.json",
                "synthetic/stylus-deep-call-stack/short.json",
                "synthetic/stylus-cold-cache/short.json",
                "synthetic/retryable-timeout-sweep/short.json",
            ]),
            Self::Nightly => pick(&[
                "synthetic/thousand-tx-block/short.json",
                "synthetic/max-calldata/short.json",
                "synthetic/precompile-fanout/short.json",
                "synthetic/stylus-deep-call-stack/short.json",
                "synthetic/stylus-cold-cache/short.json",
                "synthetic/retryable-timeout-sweep/short.json",
            ]),
        }
    }
}

fn main() -> eyre::Result<()> {
    let cli = Cli::parse();
    init_logging(&cli.log_level);
    match cli.command {
        Commands::Run(c) => run_cmd(c),
        Commands::Abba(c) => abba_cmd(c),
        Commands::Compare(c) => compare_cmd(c),
        Commands::Profile(c) => profile_cmd(c),
        Commands::Bench(c) => bench_cmd(c),
        Commands::BenchCompare(c) => bench_compare_cmd(c),
    }
}

fn init_logging(level: &str) {
    let filter = EnvFilter::try_from_default_env().unwrap_or_else(|_| EnvFilter::new(level));
    fmt().with_env_filter(filter).with_target(false).init();
}

fn run_cmd(cmd: RunCommand) -> eyre::Result<()> {
    let manifests = expand_manifests(&cmd.manifests)?;
    if manifests.is_empty() {
        bail!("no manifests found");
    }
    std::fs::create_dir_all(&cmd.out)?;
    for (path, manifest) in &manifests {
        info!(manifest = %path.display(), mode = ?cmd.mode, "running");
        let workload = build_workload(manifest)?;
        let runner_cfg = RunnerConfig {
            rolling_window_blocks: cmd.window.unwrap_or(manifest.metrics.rolling_window_blocks),
            abort_on_block_error: cmd.abort_on_error,
        };
        let result = match cmd.mode {
            RunnerMode::InProcess => InProcessRunner::new(runner_cfg).run(workload)?,
            RunnerMode::Subprocess => {
                let safe = manifest.name.replace('/', "__");
                let data_dir = std::env::temp_dir()
                    .join("arbreth-bench-subprocess")
                    .join(format!("{safe}-{}", std::process::id()));
                if data_dir.exists() {
                    std::fs::remove_dir_all(&data_dir)?;
                }
                let sub = SubprocessConfig::new(
                    cmd.arbreth_binary.clone(),
                    cmd.genesis.clone(),
                    data_dir,
                );
                SubprocessRunner::new(runner_cfg, sub).run(workload)?
            }
        };
        let safe_name = manifest.name.replace('/', "__");
        let json_out = cmd.out.join(format!("{safe_name}.json"));
        let csv_out = cmd.out.join(format!("{safe_name}-blocks.csv"));
        let win_out = cmd.out.join(format!("{safe_name}-windows.csv"));
        write_json(&result, &json_out)?;
        report::csv::write_run_blocks_csv(&result, &csv_out)?;
        report::csv::write_run_windows_csv(&result, &win_out)?;
        let summary = markdown::render_run_summary(&result);
        println!("{summary}");
    }
    Ok(())
}

fn abba_cmd(cmd: AbbaCommand) -> eyre::Result<()> {
    let manifests_paths: Vec<PathBuf> = if let Some(p) = cmd.preset {
        p.manifests()
    } else {
        cmd.manifests.clone()
    };
    if manifests_paths.is_empty() {
        bail!("supply --manifests or --preset");
    }
    if cmd.baseline_bin.is_some() != cmd.feature_bin.is_some() {
        bail!("--baseline-bin and --feature-bin must be supplied together");
    }
    let subprocess_mode = cmd.baseline_bin.is_some();
    let manifests = expand_manifests(&manifests_paths)?;
    std::fs::create_dir_all(&cmd.out)?;
    let mut full_md = String::new();
    let mut any_regression = false;
    for (path, manifest) in &manifests {
        info!(manifest = %path.display(), "abba");
        let cfg = AbbaConfig {
            iterations: cmd.iterations,
            bootstrap_iters: cmd.bootstrap_iters,
            tolerance_pct: cmd.tolerance_pct,
            seed: 0xC0FF_EE12_3456_789A,
            runner: RunnerConfig {
                rolling_window_blocks: manifest.metrics.rolling_window_blocks,
                abort_on_block_error: false,
            },
        };
        let result: AbbaResult = if subprocess_mode {
            run_abba_subprocess(&cfg, manifest, &cmd)?
        } else {
            run_abba_in_process(&cfg, manifest)?
        };
        let safe_name = manifest.name.replace('/', "__");
        let json_out = cmd.out.join(format!("{safe_name}-abba.json"));
        let csv_out = cmd.out.join(format!("{safe_name}-abba.csv"));
        write_json(&result, &json_out)?;
        report::csv::write_abba_deltas_csv(&result, &csv_out)?;
        let md = markdown::render_abba(&result);
        println!("{md}");
        full_md.push_str(&md);
        full_md.push('\n');
        if matches!(result.verdict, Verdict::Regression { .. }) {
            any_regression = true;
        }
    }
    if let Some(out) = cmd.markdown_out {
        if let Some(p) = out.parent() {
            std::fs::create_dir_all(p)?;
        }
        std::fs::write(&out, full_md)?;
    }
    if any_regression && cmd.fail_on_regression {
        bail!("at least one manifest regressed beyond tolerance");
    }
    Ok(())
}

fn run_abba_in_process(cfg: &AbbaConfig, manifest: &Manifest) -> eyre::Result<AbbaResult> {
    let runner_cfg_b = cfg.runner.clone();
    let runner_cfg_f = cfg.runner.clone();
    let m_b = manifest.clone();
    let m_f = manifest.clone();
    run_abba(
        cfg,
        &manifest.name,
        move || {
            let w = build_workload(&m_b)?;
            let r: Box<dyn BenchRunner> = Box::new(InProcessRunner::new(runner_cfg_b.clone()));
            Ok((w, r))
        },
        move || {
            let w = build_workload(&m_f)?;
            let r: Box<dyn BenchRunner> = Box::new(InProcessRunner::new(runner_cfg_f.clone()));
            Ok((w, r))
        },
    )
}

fn run_abba_subprocess(
    cfg: &AbbaConfig,
    manifest: &Manifest,
    cmd: &AbbaCommand,
) -> eyre::Result<AbbaResult> {
    let manifest_slug = manifest.name.replace('/', "_");
    let bench_dir = std::env::temp_dir()
        .join("arbreth-bench-abba")
        .join(&manifest_slug);
    if bench_dir.exists() {
        std::fs::remove_dir_all(&bench_dir)?;
    }
    std::fs::create_dir_all(&bench_dir)?;
    let baseline_bin = cmd.baseline_bin.clone().expect("checked by caller");
    let feature_bin = cmd.feature_bin.clone().expect("checked by caller");
    let genesis = cmd.genesis.clone();
    let runner_cfg_b = cfg.runner.clone();
    let runner_cfg_f = cfg.runner.clone();
    let bench_dir_b = bench_dir.clone();
    let bench_dir_f = bench_dir;
    let genesis_b = genesis.clone();
    let genesis_f = genesis;
    let m_b = manifest.clone();
    let m_f = manifest.clone();
    let mut baseline_id: u64 = 0;
    let mut feature_id: u64 = 0;
    run_abba(
        cfg,
        &manifest.name,
        move || {
            baseline_id += 1;
            let w = build_workload(&m_b)?;
            let data_dir = bench_dir_b.join(format!("baseline-{baseline_id}"));
            let mut sub = SubprocessConfig::new(baseline_bin.clone(), genesis_b.clone(), data_dir);
            sub.http_port = 38545;
            sub.authrpc_port = 38551;
            let r: Box<dyn BenchRunner> =
                Box::new(SubprocessRunner::new(runner_cfg_b.clone(), sub));
            Ok((w, r))
        },
        move || {
            feature_id += 1;
            let w = build_workload(&m_f)?;
            let data_dir = bench_dir_f.join(format!("feature-{feature_id}"));
            let mut sub = SubprocessConfig::new(feature_bin.clone(), genesis_f.clone(), data_dir);
            sub.http_port = 38645;
            sub.authrpc_port = 38651;
            let r: Box<dyn BenchRunner> =
                Box::new(SubprocessRunner::new(runner_cfg_f.clone(), sub));
            Ok((w, r))
        },
    )
}

fn compare_cmd(cmd: CompareCommand) -> eyre::Result<()> {
    let baseline: RunResult = read_json(&cmd.baseline)?;
    let feature: RunResult = read_json(&cmd.feature)?;
    let report: ComparisonReport = compare(
        &baseline,
        &feature,
        cmd.bootstrap_iters,
        cmd.tolerance_pct,
        cmd.seed,
    );
    let md = markdown::render_comparison(&report);
    println!("{md}");
    if let Some(out) = cmd.out {
        write_json(&report, &out)?;
    }
    if matches!(report.verdict, Verdict::Regression { .. }) {
        bail!("regression detected");
    }
    Ok(())
}

fn profile_cmd(cmd: ProfileCommand) -> eyre::Result<()> {
    let manifest = Manifest::from_path(&cmd.manifest)?;
    let mut workload = build_workload(&manifest)?;
    if let Some(n) = cmd.block_count_override {
        workload.blocks.truncate(n);
    }
    let mut runner = InProcessRunner::new(RunnerConfig::default());
    let result = runner.run(workload)?;
    println!("{}", markdown::render_run_summary(&result));
    Ok(())
}

fn bench_cmd(cmd: BenchCommand) -> eyre::Result<()> {
    let manifests = expand_manifests(&cmd.synthetic)?;
    if manifests.is_empty() && !cmd.synthetic.is_empty() {
        bail!("no manifests found");
    }
    // Build every workload before the first node run so a bad manifest fails fast.
    let stages = manifests
        .iter()
        .map(|(_, manifest)| {
            Ok(SyntheticStage {
                workload: build_workload(manifest)?,
                genesis: cmd.genesis.clone(),
            })
        })
        .collect::<eyre::Result<Vec<_>>>()?;
    let work_dir = tempfile::tempdir()?;
    let config = BenchConfig {
        repetitions: cmd.repetitions,
        arbreth_binary: cmd.arbreth_binary,
        work_dir: work_dir.path().to_path_buf(),
    };
    let mut runs = Vec::new();
    for stage in &stages {
        info!(manifest = stage.workload.manifest_name, "bench");
        runs.push(stage.run(&config)?);
    }
    if let Some(args) = cmd.historical_replay {
        install_interrupt_handler();
        let stage = HistoricalReplayStage {
            chain: args.chain,
            from: args.from,
            count: args.count,
            end_hash: args.end_hash,
            datadir: args.datadir,
        };
        info!(
            chain = stage.chain,
            from = stage.from,
            count = stage.count,
            "bench"
        );
        runs.push(stage.run(&config)?);
    }
    let record = BenchRecord::new(cmd.commit, cmd.setup, runs);
    write_json(&record, &cmd.out)?;
    println!("{}", cmd.out.display());
    if let Some(report) = cmd.report {
        fs::write(&report, render_record(&record, &StageDefinitions::load()?))?;
        println!("{}", report.display());
    }
    Ok(())
}

fn bench_compare_cmd(cmd: BenchCompareCommand) -> eyre::Result<()> {
    let first = BenchRecord::read(&cmd.first)?;
    let second = BenchRecord::read(&cmd.second)?;
    let definitions = cmd
        .report
        .as_ref()
        .map(|_| StageDefinitions::load())
        .transpose()?;
    let comparison = BenchComparison::new(&first, &second)?;
    write_json(&comparison, &cmd.out)?;
    println!("{}", cmd.out.display());
    if let (Some(report), Some(definitions)) = (cmd.report, definitions) {
        let labels = [cmd.labels[0].as_str(), cmd.labels[1].as_str()];
        fs::write(
            &report,
            render_comparison(&comparison, &definitions, labels),
        )?;
        println!("{}", report.display());
    }
    Ok(())
}

fn expand_manifests(paths: &[PathBuf]) -> eyre::Result<Vec<(PathBuf, Manifest)>> {
    let mut out = Vec::new();
    for p in paths {
        let meta = std::fs::metadata(p).map_err(|e| eyre!("stat {}: {e}", p.display()))?;
        if meta.is_dir() {
            out.extend(Manifest::discover(p)?);
        } else {
            let m = Manifest::from_path(p)?;
            out.push((p.clone(), m));
        }
    }
    Ok(out)
}

fn build_workload(manifest: &Manifest) -> eyre::Result<Workload> {
    let mut workload = match &manifest.messages {
        MessageSource::SyntheticGenerator { generator, params } => generate(
            &manifest.name,
            manifest.chain_id,
            manifest.arbos_version,
            generator,
            params,
        )?,
    };
    if let Some(spec) = &manifest.prewarm {
        let balance = parse_wei(&spec.balance_wei)?;
        workload.prewarm_alloc = Some(arb_bench::runner::PrewarmAlloc {
            count: spec.accounts,
            seed: spec.seed,
            balance,
        });
    }
    Ok(workload)
}

fn parse_wei(s: &str) -> eyre::Result<alloy_primitives::U256> {
    if let Some(stripped) = s.strip_prefix("0x") {
        Ok(alloy_primitives::U256::from_str_radix(stripped, 16)?)
    } else {
        Ok(alloy_primitives::U256::from_str_radix(s, 10)?)
    }
}

#[cfg(test)]
mod tests {
    use clap::CommandFactory;

    use super::*;

    #[test]
    fn cli_is_well_formed() {
        Cli::command().debug_assert();
    }

    #[test]
    fn bench_requires_a_stage() {
        let base = [
            "arbreth-bench",
            "bench",
            "--commit",
            "abc",
            "--setup",
            "local",
        ];
        assert!(Cli::try_parse_from(base).is_err());
        let with_stage = base.into_iter().chain(["--synthetic", "bench/corpus"]);
        assert!(Cli::try_parse_from(with_stage).is_ok());
        let partial = base.into_iter().chain([
            "--historical-replay",
            "robinhood-mainnet",
            "--from",
            "8000000",
        ]);
        assert!(Cli::try_parse_from(partial.clone()).is_err());
        let complete = partial.chain([
            "--count",
            "100000",
            "--end-hash",
            "f552daa0e02ad75fe09723e27f524d2cc1c6aa6e50c5f4757bda25f61549bbf8",
            "--datadir",
            "/mnt/nvme2/rh/reth",
        ]);
        assert!(Cli::try_parse_from(complete).is_ok());
    }

    #[test]
    fn bench_compare_takes_two_records() {
        let base = ["arbreth-bench", "bench-compare", "a.json"];
        assert!(Cli::try_parse_from(base).is_err());
        let two = base.into_iter().chain(["b.json"]);
        assert!(Cli::try_parse_from(two.clone()).is_ok());
        let labelled = two.chain(["--labels", "a", "b"]);
        assert!(Cli::try_parse_from(labelled.clone()).is_ok());
        let repeated = labelled.chain(["--labels", "c", "d"]);
        assert!(Cli::try_parse_from(repeated).is_err());
    }
}
