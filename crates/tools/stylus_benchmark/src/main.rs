// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

mod benchmark;
mod scenario;
mod scenarios;
mod stylus_backend;

use std::path::PathBuf;

use clap::{Parser, ValueEnum};
use scenario::Scenario;

#[derive(Parser, Debug)]
#[command(version, about, long_about = None)]
struct Args {
    #[arg(short, long)]
    output_wat_dir_path: Option<PathBuf>,

    #[arg(short, long)]
    scenario: Option<Scenario>,

    /// Number of arguments passed by the scenarios that call a function with arguments
    #[arg(short, long, default_value_t = 16)]
    number_of_arguments: usize,
}

fn handle_scenario(
    scenario: Scenario,
    number_of_arguments: usize,
    output_wat_dir_path: Option<PathBuf>,
) -> eyre::Result<()> {
    println!("Benchmarking {:?}", scenario);
    let wat = scenario::generate_wat(scenario, number_of_arguments, output_wat_dir_path);
    benchmark::benchmark(wat)
}

fn main() -> eyre::Result<()> {
    let args = Args::parse();

    match args.scenario {
        Some(scenario) => {
            handle_scenario(scenario, args.number_of_arguments, args.output_wat_dir_path)
        }
        None => {
            println!("No scenario specified, benchmarking all scenarios\n");
            for scenario in Scenario::value_variants() {
                let benchmark_result = handle_scenario(
                    *scenario,
                    args.number_of_arguments,
                    args.output_wat_dir_path.clone(),
                );
                if let Err(err) = benchmark_result {
                    return Err(err);
                }
            }
            Ok(())
        }
    }
}
