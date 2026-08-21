### Deprecated

- `--node.batch-poster.parent-chain-eip7623=auto` now logs a startup warning: the calldata-pricing auto-detection it relies on is unreliable on Amsterdam parent chains and will not be adapted. Behavior is unchanged. Declare the rule with `yes`/`no`, or set `--node.batch-poster.ignore-blob-price=true` to always post blobs.
