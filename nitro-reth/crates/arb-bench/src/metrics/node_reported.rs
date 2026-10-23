// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Metrics the node reports about itself, read from its Prometheus endpoint.

use std::collections::BTreeMap;

/// Series keyed exactly as exposed, labels included, e.g. `name{quantile="0.5"}`.
pub type Series = BTreeMap<String, f64>;

pub fn scrape(client: &reqwest::blocking::Client, url: &str) -> eyre::Result<Series> {
    let text = client.get(url).send()?.error_for_status()?.text()?;
    Ok(parse(&text))
}

pub fn parse(text: &str) -> Series {
    text.lines()
        .filter(|line| !line.starts_with('#'))
        .filter_map(|line| {
            let (key, value) = line.rsplit_once(' ')?;
            Some((key.to_string(), value.parse().ok()?))
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_skips_comments_and_keeps_labels() {
        let text = "# TYPE a counter\na 1\n\nb{quantile=\"0.5\"} 0.5\n";
        let expected = Series::from([("a".into(), 1.0), ("b{quantile=\"0.5\"}".into(), 0.5)]);
        assert_eq!(parse(text), expected);
    }
}
