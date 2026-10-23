### Fixed
- Feed-following nodes no longer report synced on a cold start before receiving any feed message

### Configuration
- Added `--node.sync-monitor.feed-wait-timeout` (default `5m`) to cap the wait for a feed message
