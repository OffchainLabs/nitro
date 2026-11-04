// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Bench records and comparisons as markdown.

use std::{collections::BTreeMap, fmt::Write as _};

use comfy_table::{Table, presets::ASCII_MARKDOWN};

use crate::{
    compare::{BenchComparison, MetricComparison, StageComparison},
    metrics::definitions::MetricDefinitions,
    record::{BenchRecord, BenchStage},
    runner::bench::MetricStatistic,
};

const SIGNIFICANT_DIGITS: i32 = 3;

const NOISE_LEGEND: &str = "`±` is (max - min) / median over the runs.";

const MARKS_LEGEND: &str = "**bold**: beyond the metric's threshold. \
`~`: either side's noise exceeds the threshold, delta not meaningful.";

/// One stage of a report: heading, quoted lines, metric table, notes under it.
struct Section {
    title: String,
    quote: Vec<String>,
    table: Table,
    notes: Vec<String>,
}

pub fn render_record(record: &BenchRecord) -> String {
    let provenance = &record.provenance;
    let header = format!(
        "`{:.10}` {:.10} · setup `{}`",
        provenance.commit, provenance.date, provenance.setup
    );
    let sections = record.runs.iter().map(|run| {
        let BenchStage::Synthetic { corpus, .. } = &run.stage;
        let rows = run
            .result
            .metrics
            .iter()
            .map(|(name, statistic)| vec![format!("`{name}`"), measurement(statistic)]);
        Section {
            title: format!("`{corpus}` · {} runs", run.result.samples.len()),
            quote: vec![format!("`{}`", run.command)],
            table: table(&["Metric", "median"], rows),
            notes: vec![],
        }
    });
    render(&header, sections, vec![], &[NOISE_LEGEND])
}

pub fn render_comparison(comparison: &BenchComparison, definitions: &MetricDefinitions) -> String {
    let (first, second) = (&comparison.first, &comparison.second);
    let header = format!(
        "baseline `{:.10}` {:.10} · current `{:.10}` {:.10} · setup `{}`",
        first.commit, first.date, second.commit, second.date, first.setup
    );
    let mut sections = vec![];
    let mut only_in_a = BTreeMap::new();
    let mut only_in_b = BTreeMap::new();
    for stage in &comparison.stages {
        match stage {
            StageComparison::Compared {
                stage: BenchStage::Synthetic { corpus, .. },
                first_repetitions,
                second_repetitions,
                first_command,
                second_command,
                metrics,
            } => {
                let rows = metrics.iter().filter_map(|(name, metric)| match metric {
                    MetricComparison::Compared { first, second } => Some(vec![
                        format!("`{name}`"),
                        measurement(first),
                        measurement(second),
                        delta(first, second, definitions.threshold(name)),
                    ]),
                    _ => None,
                });
                let quote = if first_command == second_command {
                    vec![]
                } else {
                    vec![
                        "Node command differs.".into(),
                        format!("baseline: `{first_command}`"),
                        format!("current: `{second_command}`"),
                    ]
                };
                sections.push(Section {
                    title: format!("`{corpus}` · {first_repetitions} vs {second_repetitions} runs"),
                    quote,
                    table: table(&["Metric", "baseline", "current", "delta"], rows),
                    notes: metric_notes(metrics),
                });
            }
            StageComparison::OnlyInFirst {
                stage: BenchStage::Synthetic { corpus, digest },
            } => {
                only_in_a.insert(corpus, digest);
            }
            StageComparison::OnlyInSecond {
                stage: BenchStage::Synthetic { corpus, digest },
            } => {
                only_in_b.insert(corpus, digest);
            }
        }
    }
    let mut trailer = vec![];
    if sections.is_empty() {
        trailer.push("No stage in common, nothing compared.".into());
    }
    trailer.extend(stage_notes(only_in_a, only_in_b));
    let legend: &[&str] = if sections.is_empty() {
        &[]
    } else {
        &[NOISE_LEGEND, MARKS_LEGEND]
    };
    render(&header, sections, trailer, legend)
}

fn render(
    header: &str,
    sections: impl IntoIterator<Item = Section>,
    trailer: Vec<String>,
    legend: &[&str],
) -> String {
    let mut s = String::new();
    let _ = writeln!(s, "{header}");
    for section in sections {
        let _ = writeln!(s);
        let _ = writeln!(s, "#### {}", section.title);
        if !section.quote.is_empty() {
            let _ = writeln!(s);
            for line in &section.quote {
                let _ = writeln!(s, "> {line}");
            }
        }
        let _ = writeln!(s);
        let _ = writeln!(s, "{}", section.table);
        if !section.notes.is_empty() {
            let _ = writeln!(s);
            let _ = writeln!(s, "{}", section.notes.join("\n"));
        }
    }
    if !trailer.is_empty() {
        let _ = writeln!(s);
        let _ = writeln!(s, "{}", trailer.join("\n"));
    }
    if !legend.is_empty() {
        let _ = writeln!(s);
        let _ = writeln!(s, "{}", legend.join(" "));
    }
    s
}

fn table(header: &[&str], rows: impl IntoIterator<Item = Vec<String>>) -> Table {
    let mut table = Table::new();
    table.load_preset(ASCII_MARKDOWN).set_header(header);
    for row in rows {
        table.add_row(row);
    }
    table
}

/// Median with its noise floor, padded so the `±` lines up down the column.
fn measurement(statistic: &MetricStatistic) -> String {
    if statistic.median == 0.0 {
        return "`0`".into();
    }
    format!(
        "`{:<7} ±{}`",
        si(statistic.median),
        percent(noise(statistic))
    )
}

fn noise(statistic: &MetricStatistic) -> f64 {
    (statistic.max - statistic.min) / statistic.median
}

fn delta(a: &MetricStatistic, b: &MetricStatistic, threshold: f64) -> String {
    if a.median == 0.0 || b.median == 0.0 {
        return String::new();
    }
    let delta = (b.median - a.median) / a.median;
    let mut cell = format!("{:+.1}%", delta * 100.0).replace("-0.0%", "+0.0%");
    if delta.abs() > threshold {
        cell = format!("**{cell}**");
    }
    if noise(a) > threshold || noise(b) > threshold {
        cell.push_str(" ~");
    }
    cell
}

fn metric_notes(metrics: &BTreeMap<String, MetricComparison>) -> Vec<String> {
    metrics
        .iter()
        .filter_map(|(name, metric)| match metric {
            MetricComparison::Compared { .. } => None,
            MetricComparison::OnlyInFirst { statistic } => {
                Some(format!("- `{name}` only in baseline: {}", si(statistic.median)))
            }
            MetricComparison::OnlyInSecond { statistic } => {
                Some(format!("- `{name}` only in current: {}", si(statistic.median)))
            }
            MetricComparison::Partial {
                first_samples,
                second_samples,
            } => Some(format!(
                "- `{name}` missing in some runs: baseline {first_samples}, current {second_samples}"
            )),
        })
        .collect()
}

/// Same corpus on both sides means its inputs changed.
fn stage_notes(
    only_in_a: BTreeMap<&String, &String>,
    mut only_in_b: BTreeMap<&String, &String>,
) -> Vec<String> {
    let mut notes: Vec<String> = only_in_a
        .into_iter()
        .map(|(corpus, digest_a)| match only_in_b.remove(corpus) {
            Some(digest_b) => {
                format!("- `{corpus}` inputs changed: `{digest_a}` vs `{digest_b}`")
            }
            None => format!("- `{corpus}` only in baseline"),
        })
        .collect();
    notes.extend(
        only_in_b
            .keys()
            .map(|corpus| format!("- `{corpus}` only in current")),
    );
    notes
}

/// One decimal below 10%, none above.
fn percent(ratio: f64) -> String {
    let value = ratio * 100.0;
    if value < 9.95 {
        format!("{value:.1}%")
    } else {
        format!("{value:.0}%")
    }
}

/// Rounded to `SIGNIFICANT_DIGITS`, with an SI prefix, no unit.
fn si(value: f64) -> String {
    if value == 0.0 {
        return "0".into();
    }
    let magnitude = value.abs().log10().floor() as i32;
    let unit = 10f64.powi(magnitude - SIGNIFICANT_DIGITS + 1);
    let value = (value / unit).round() * unit;
    let exponent = (value.abs().log10().floor() as i32)
        .div_euclid(3)
        .clamp(-3, 4);
    let scaled = value / 1000f64.powi(exponent);
    let prefix = ["n", "µ", "m", "", "k", "M", "G", "T"][(exponent + 3) as usize];
    let integer_digits = scaled.abs().log10().floor() as i32 + 1;
    let decimals = (SIGNIFICANT_DIGITS - integer_digits).max(0) as usize;
    format!("{scaled:.decimals$} {prefix}")
        .trim_end()
        .to_string()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        record::{Provenance, StageRun},
        runner::bench::BenchResult,
    };

    fn statistic(median: f64, spread: f64) -> MetricStatistic {
        MetricStatistic {
            median,
            min: median - spread,
            max: median + spread,
        }
    }

    #[test]
    fn cells() {
        let quiet = statistic(100.0, 1.0);
        let noisy = statistic(85.0, 20.0);
        let zero = statistic(0.0, 0.0);
        assert_eq!(measurement(&quiet), "`100     ±2.0%`");
        assert_eq!(measurement(&noisy), "`85.0    ±47%`");
        assert_eq!(measurement(&zero), "`0`");
        assert_eq!(delta(&quiet, &quiet, 0.1), "+0.0%");
        assert_eq!(delta(&quiet, &statistic(85.0, 1.0), 0.1), "**-15.0%**");
        assert_eq!(delta(&quiet, &statistic(85.0, 1.0), 0.2), "-15.0%");
        assert_eq!(delta(&quiet, &noisy, 0.1), "**-15.0%** ~");
        assert_eq!(delta(&quiet, &zero, 0.1), "");
        assert_eq!(delta(&quiet, &statistic(99.99, 1.0), 0.1), "+0.0%");
        assert_eq!(percent(0.0996), "10%");
    }

    #[test]
    fn si_formatting() {
        assert_eq!(si(1_647_048_305.0), "1.65 G");
        assert_eq!(si(78_509.3), "78.5 k");
        assert_eq!(si(750.24), "750");
        assert_eq!(si(0.190584), "191 m");
        assert_eq!(si(0.000143), "143 µ");
        assert_eq!(si(-0.25), "-250 m");
        assert_eq!(si(999.6), "1.00 k");
        assert_eq!(si(0.9995), "1.00");
    }

    #[test]
    fn notes_and_command_diff() {
        let definitions: MetricDefinitions =
            serde_json::from_value(serde_json::json!({ "threshold": 0.1, "metrics": [] })).unwrap();
        let provenance = |commit: &str| Provenance {
            commit: commit.into(),
            setup: "local".into(),
            date: "2026-11-03T10:00:00Z".into(),
        };
        let synthetic = |corpus: &str, digest: &str| BenchStage::Synthetic {
            corpus: corpus.into(),
            digest: digest.into(),
        };
        let comparison = BenchComparison {
            first: provenance("aaaaaaaaaaaa"),
            second: provenance("bbbbbbbbbbbb"),
            stages: vec![
                StageComparison::Compared {
                    stage: synthetic("synthetic/x/short", "keccak256:1"),
                    first_repetitions: 3,
                    second_repetitions: 1,
                    first_command: "arb-reth node".into(),
                    second_command: "arb-reth node --flag".into(),
                    metrics: BTreeMap::from([
                        (
                            "cpu".to_string(),
                            MetricComparison::OnlyInFirst {
                                statistic: statistic(2.0, 0.0),
                            },
                        ),
                        (
                            "rss".to_string(),
                            MetricComparison::Partial {
                                first_samples: 1,
                                second_samples: 3,
                            },
                        ),
                    ]),
                },
                StageComparison::OnlyInFirst {
                    stage: synthetic("synthetic/y/short", "keccak256:1"),
                },
                StageComparison::OnlyInFirst {
                    stage: synthetic("synthetic/z/short", "keccak256:1"),
                },
                StageComparison::OnlyInSecond {
                    stage: synthetic("synthetic/y/short", "keccak256:2"),
                },
            ],
        };
        let report = render_comparison(&comparison, &definitions);
        for line in [
            "baseline `aaaaaaaaaa` 2026-11-03 · current `bbbbbbbbbb` 2026-11-03 · setup `local`",
            "#### `synthetic/x/short` · 3 vs 1 runs",
            "> baseline: `arb-reth node`\n> current: `arb-reth node --flag`",
            "- `cpu` only in baseline: 2.00\n- `rss` missing in some runs: baseline 1, current 3",
            "- `synthetic/y/short` inputs changed: `keccak256:1` vs `keccak256:2`\n- `synthetic/z/short` only in baseline",
            MARKS_LEGEND,
        ] {
            assert!(report.contains(line), "missing {line:?} in:\n{report}");
        }
    }

    #[test]
    fn record_report() {
        let run = StageRun {
            stage: BenchStage::Synthetic {
                corpus: "synthetic/x/short".into(),
                digest: "keccak256:1".into(),
            },
            command: "arb-reth node".into(),
            result: BenchResult::new(vec![
                [("gas".to_string(), 99.0)].into(),
                [("gas".to_string(), 101.0)].into(),
            ]),
        };
        let record = BenchRecord::new("aaaaaaaaaaaa".into(), "local".into(), vec![run]);
        let report = render_record(&record);
        for line in [
            "`aaaaaaaaaa` ",
            "#### `synthetic/x/short` · 2 runs",
            "> `arb-reth node`",
            "| `gas`",
            "`100     ±2.0%`",
            NOISE_LEGEND,
        ] {
            assert!(report.contains(line), "missing {line:?} in:\n{report}");
        }
    }

    #[test]
    fn nothing_compared() {
        let comparison = BenchComparison {
            first: Provenance {
                commit: "a".into(),
                setup: "local".into(),
                date: "2026-11-03".into(),
            },
            second: Provenance {
                commit: "b".into(),
                setup: "local".into(),
                date: "2026-11-03".into(),
            },
            stages: vec![StageComparison::OnlyInSecond {
                stage: BenchStage::Synthetic {
                    corpus: "synthetic/x/short".into(),
                    digest: "keccak256:1".into(),
                },
            }],
        };
        let definitions: MetricDefinitions =
            serde_json::from_value(serde_json::json!({ "threshold": 0.1, "metrics": [] })).unwrap();
        let report = render_comparison(&comparison, &definitions);
        assert!(
            report.contains("No stage in common, nothing compared."),
            "{report}"
        );
        assert!(
            report.contains("- `synthetic/x/short` only in current"),
            "{report}"
        );
        assert!(!report.contains(NOISE_LEGEND), "{report}");
    }
}
