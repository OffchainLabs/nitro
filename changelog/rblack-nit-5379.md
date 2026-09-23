### Changed
- `Sequencer.Pause` waits out a running sequencing turn, so neither transactions nor delayed messages queued after it returns are sequenced until `Activate`
