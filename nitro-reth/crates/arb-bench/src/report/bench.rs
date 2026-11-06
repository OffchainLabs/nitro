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
    stage::StageDefinitions,
};

const SIGNIFICANT_DIGITS: i32 = 3;

const NOISE_LEGEND: &str = "`±` is (max - min) / median over the runs.";

const MARKS_LEGEND: &str = "**bold**: beyond the metric's threshold. \
`~`: either side's noise exceeds the threshold, delta not meaningful.";

struct Section {
    title: String,
    table: Table,
    notes: Vec<String>,
}

pub fn render_record(record: &BenchRecord, definitions: &StageDefinitions) -> String {
    let sections = record.runs.iter().map(|run| {
        let (zero, measured): (Vec<_>, Vec<_>) = run
            .result
            .metrics
            .iter()
            .partition(|(_, statistic)| statistic.median == 0.0);
        let rows = measured.into_iter().map(|(name, statistic)| {
            let unit = definitions.of(&run.stage).unit(name);
            vec![name.clone(), measurement(statistic, unit)]
        });
        let zero_note = (!zero.is_empty()).then(|| {
            let names: Vec<_> = zero.into_iter().map(|(name, _)| name.as_str()).collect();
            format!("- zero: {}", names.join(", "))
        });
        Section {
            title: format!(
                "<code>{}</code> · {} runs",
                run.stage.name(),
                run.result.samples.len()
            ),
            table: markdown_table(&["Metric", "median"], rows),
            notes: zero_note.into_iter().collect(),
        }
    });
    render(None, sections, vec![], &[NOISE_LEGEND])
}

pub fn render_comparison(
    comparison: &BenchComparison,
    definitions: &StageDefinitions,
    labels: [&str; 2],
) -> String {
    let (first, second) = (&comparison.first, &comparison.second);
    let [first_label, second_label] = labels;
    let header = format!(
        "{first_label} `{:.10}` {:.10} · {second_label} `{:.10}` {:.10} · setup `{}`",
        first.commit, first.date, second.commit, second.date, first.setup
    );
    let mut sections = vec![];
    let mut only_in_first = BTreeMap::new();
    let mut only_in_second = BTreeMap::new();
    let mut only_in = vec![];
    for stage in &comparison.stages {
        match stage {
            StageComparison::Compared {
                stage,
                first_repetitions,
                second_repetitions,
                first_command,
                second_command,
                metrics,
            } => {
                let stage_definitions = definitions.of(stage);
                let rows = metrics.iter().filter_map(|(name, metric)| match metric {
                    MetricComparison::Compared { first, second } => Some(vec![
                        name.clone(),
                        measurement(first, stage_definitions.unit(name)),
                        measurement(second, stage_definitions.unit(name)),
                        delta(first, second, stage_definitions.threshold(name)),
                    ]),
                    _ => None,
                });
                let command_note =
                    (first_command != second_command).then(|| "- node command differs".to_string());
                sections.push(Section {
                    title: format!(
                        "<code>{}</code> · {first_repetitions} vs {second_repetitions} runs",
                        stage.name()
                    ),
                    table: markdown_table(&["Metric", first_label, second_label, "delta"], rows),
                    notes: command_note
                        .into_iter()
                        .chain(metric_notes(metrics, stage_definitions, labels))
                        .collect(),
                });
            }
            StageComparison::OnlyInFirst {
                stage: BenchStage::Synthetic { corpus, digest },
            } => {
                only_in_first.insert(corpus, digest);
            }
            StageComparison::OnlyInSecond {
                stage: BenchStage::Synthetic { corpus, digest },
            } => {
                only_in_second.insert(corpus, digest);
            }
            StageComparison::OnlyInFirst { stage } => {
                only_in.push(format!("- `{}` only in {first_label}", stage.name()));
            }
            StageComparison::OnlyInSecond { stage } => {
                only_in.push(format!("- `{}` only in {second_label}", stage.name()));
            }
        }
    }
    let mut trailer = vec![];
    if sections.is_empty() {
        trailer.push("No stage in common, nothing compared.".into());
    }
    trailer.extend(stage_notes(only_in_first, only_in_second, labels));
    trailer.extend(only_in);
    let legend: &[&str] = if sections.is_empty() {
        &[]
    } else {
        &[NOISE_LEGEND, MARKS_LEGEND]
    };
    render(Some(header), sections, trailer, legend)
}

fn render(
    header: Option<String>,
    sections: impl IntoIterator<Item = Section>,
    trailer: Vec<String>,
    legend: &[&str],
) -> String {
    let mut report = String::new();
    if let Some(header) = header {
        let _ = writeln!(report, "{header}");
        let _ = writeln!(report);
    }
    for section in sections {
        let _ = writeln!(report, "<details>");
        let _ = writeln!(report, "<summary>{}</summary>", section.title);
        let _ = writeln!(report);
        let _ = writeln!(report, "{}", section.table);
        if !section.notes.is_empty() {
            let _ = writeln!(report);
            let _ = writeln!(report, "{}", section.notes.join("\n"));
        }
        let _ = writeln!(report, "</details>");
        let _ = writeln!(report);
    }
    if !trailer.is_empty() {
        let _ = writeln!(report, "{}", trailer.join("\n"));
        let _ = writeln!(report);
    }
    if !legend.is_empty() {
        let _ = writeln!(report, "{}", legend.join(" "));
    }
    report
}

fn markdown_table(header: &[&str], rows: impl IntoIterator<Item = Vec<String>>) -> Table {
    let mut table = Table::new();
    table.load_preset(ASCII_MARKDOWN).set_header(header);
    for row in rows {
        table.add_row(row);
    }
    table
}

fn measurement(statistic: &MetricStatistic, unit: Option<&str>) -> String {
    if statistic.median == 0.0 {
        return "`0`".into();
    }
    format!(
        "`{} ±{}`",
        format_compact(statistic.median, unit),
        percent(noise(statistic))
    )
}

fn noise(statistic: &MetricStatistic) -> f64 {
    (statistic.max - statistic.min) / statistic.median
}

fn delta(baseline: &MetricStatistic, current: &MetricStatistic, threshold: f64) -> String {
    if baseline.median == 0.0 || current.median == 0.0 {
        return String::new();
    }
    let delta = (current.median - baseline.median) / baseline.median;
    let mut cell = format!("{:+.1}%", delta * 100.0).replace("-0.0%", "+0.0%");
    if delta.abs() > threshold {
        cell = format!("**{cell}**");
    }
    if noise(baseline) > threshold || noise(current) > threshold {
        cell.push_str(" ~");
    }
    cell
}

fn metric_notes(
    metrics: &BTreeMap<String, MetricComparison>,
    definitions: &MetricDefinitions,
    [first_label, second_label]: [&str; 2],
) -> Vec<String> {
    metrics
        .iter()
        .filter_map(|(name, metric)| match metric {
            MetricComparison::Compared { .. } => None,
            MetricComparison::OnlyInFirst { statistic } => {
                Some(format!(
                    "- `{name}` only in {first_label}: {}",
                    format_compact(statistic.median, definitions.unit(name))
                ))
            }
            MetricComparison::OnlyInSecond { statistic } => {
                Some(format!(
                    "- `{name}` only in {second_label}: {}",
                    format_compact(statistic.median, definitions.unit(name))
                ))
            }
            MetricComparison::Partial {
                first_samples,
                second_samples,
            } => Some(format!(
                "- `{name}` missing in some runs: {first_label} {first_samples}, {second_label} {second_samples}"
            )),
        })
        .collect()
}

/// Same corpus on both sides means its inputs changed.
fn stage_notes(
    only_in_first: BTreeMap<&String, &String>,
    mut only_in_second: BTreeMap<&String, &String>,
    [first_label, second_label]: [&str; 2],
) -> Vec<String> {
    let mut notes: Vec<String> = only_in_first
        .into_iter()
        .map(
            |(corpus, first_digest)| match only_in_second.remove(corpus) {
                Some(second_digest) => {
                    format!("- `{corpus}` inputs changed: `{first_digest}` vs `{second_digest}`")
                }
                None => format!("- `{corpus}` only in {first_label}"),
            },
        )
        .collect();
    notes.extend(
        only_in_second
            .keys()
            .map(|corpus| format!("- `{corpus}` only in {second_label}")),
    );
    notes
}

fn percent(ratio: f64) -> String {
    let value = ratio * 100.0;
    if value < 9.95 {
        format!("{value:.1}%")
    } else {
        format!("{value:.0}%")
    }
}

fn format_compact(value: f64, unit: Option<&str>) -> String {
    if value == 0.0 {
        return "0".into();
    }
    let magnitude = value.abs().log10().floor() as i32;
    let step = 10f64.powi(magnitude - SIGNIFICANT_DIGITS + 1);
    let value = (value / step).round() * step;
    let exponent = (value.abs().log10().floor() as i32)
        .div_euclid(3)
        .clamp(-3, 4);
    let scaled = value / 1000f64.powi(exponent);
    let prefix = ["n", "µ", "m", "", "k", "M", "G", "T"][(exponent + 3) as usize];
    let integer_digits = scaled.abs().log10().floor() as i32 + 1;
    let decimals = (SIGNIFICANT_DIGITS - integer_digits).max(0) as usize;
    format!("{scaled:.decimals$} {prefix}{}", unit.unwrap_or(""))
        .trim_end()
        .to_string()
}

#[cfg(test)]
mod tests {
    use serde_json::{from_value, json};

    use super::*;
    use crate::{
        record::{Provenance, StageRun},
        runner::bench::BenchResult,
    };

    fn both(definitions: MetricDefinitions) -> StageDefinitions {
        StageDefinitions {
            synthetic: definitions.clone(),
            historical_replay: definitions,
        }
    }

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
        assert_eq!(measurement(&quiet, None), "`100 ±2.0%`");
        assert_eq!(measurement(&noisy, None), "`85.0 ±47%`");
        assert_eq!(measurement(&zero, None), "`0`");
        assert_eq!(
            measurement(&statistic(17.0, 0.0), Some("s")),
            "`17.0 s ±0.0%`"
        );
        assert_eq!(
            measurement(&statistic(7.3e8, 0.0), Some("gas/s")),
            "`730 Mgas/s ±0.0%`"
        );
        assert_eq!(delta(&quiet, &quiet, 0.1), "+0.0%");
        assert_eq!(delta(&quiet, &statistic(85.0, 1.0), 0.1), "**-15.0%**");
        assert_eq!(delta(&quiet, &statistic(85.0, 1.0), 0.2), "-15.0%");
        assert_eq!(delta(&quiet, &noisy, 0.1), "**-15.0%** ~");
        assert_eq!(delta(&quiet, &zero, 0.1), "");
        assert_eq!(delta(&quiet, &statistic(99.99, 1.0), 0.1), "+0.0%");
        assert_eq!(percent(0.0996), "10%");
    }

    #[test]
    fn compact_formatting() {
        assert_eq!(format_compact(1_647_048_305.0, None), "1.65 G");
        assert_eq!(format_compact(78_509.3, None), "78.5 k");
        assert_eq!(format_compact(750.24, None), "750");
        assert_eq!(format_compact(0.190584, None), "191 m");
        assert_eq!(format_compact(0.000143, None), "143 µ");
        assert_eq!(format_compact(-0.25, None), "-250 m");
        assert_eq!(format_compact(999.6, None), "1.00 k");
        assert_eq!(format_compact(0.9995, None), "1.00");
    }

    #[test]
    fn notes_and_command_diff() {
        let definitions: MetricDefinitions = from_value(json!({
            "threshold": 0.1,
            "metrics": [{ "kind": "series", "name": "cpu", "unit": "s" }]
        }))
        .unwrap();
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
        let report = render_comparison(&comparison, &both(definitions), ["baseline", "current"]);
        for line in [
            "baseline `aaaaaaaaaa` 2026-11-03 · current `bbbbbbbbbb` 2026-11-03 · setup `local`",
            "<summary><code>synthetic/x/short</code> · 3 vs 1 runs</summary>",
            "- node command differs\n- `cpu` only in baseline: 2.00 s\n- `rss` missing in some runs: baseline 1, current 3",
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
                [("gas".to_string(), 99.0), ("stall".to_string(), 0.0)].into(),
                [("gas".to_string(), 101.0), ("stall".to_string(), 0.0)].into(),
            ]),
        };
        let record = BenchRecord::new("aaaaaaaaaaaa".into(), "local".into(), vec![run]);
        let definitions: MetricDefinitions =
            from_value(json!({ "threshold": 0.1, "metrics": [] })).unwrap();
        let report = render_record(&record, &both(definitions));
        for line in [
            "<summary><code>synthetic/x/short</code> · 2 runs</summary>",
            "| gas ",
            "`100 ±2.0%`",
            "- zero: stall\n</details>",
            NOISE_LEGEND,
        ] {
            assert!(report.contains(line), "missing {line:?} in:\n{report}");
        }
        assert!(!report.contains("| stall"), "{report}");
    }

    #[test]
    fn historical_replay_stage_only_in_one_record() {
        let provenance = Provenance {
            commit: "a".into(),
            setup: "local".into(),
            date: "2026-11-06".into(),
        };
        let comparison = BenchComparison {
            first: provenance.clone(),
            second: provenance,
            stages: vec![StageComparison::OnlyInFirst {
                stage: BenchStage::HistoricalReplay {
                    chain: "robinhood-mainnet".into(),
                    from: 8_000_000,
                    count: 100_000,
                },
            }],
        };
        let definitions: MetricDefinitions =
            from_value(json!({ "threshold": 0.1, "metrics": [] })).unwrap();
        let report = render_comparison(&comparison, &both(definitions), ["baseline", "current"]);
        assert!(
            report.contains("- `robinhood-mainnet 8000001..8100000` only in baseline"),
            "{report}"
        );
        assert!(!report.contains("inputs changed"), "{report}");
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
            from_value(json!({ "threshold": 0.1, "metrics": [] })).unwrap();
        let report = render_comparison(&comparison, &both(definitions), ["baseline", "current"]);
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
