### Removed
- Removed the native MEL message extractor, the MEL replay binaries (`mel-replay`, `unified-replay`) and their build targets, the MEL database schema, and the `test-mel` gated test suite. The inbox reader and tracker are now the only message ingestion path

### Configuration
- Removed the `--node.message-extraction.*` flags. A node started with them now fails configuration parsing, and a database written by a message-extraction build is rejected at startup rather than being read as an empty legacy database
