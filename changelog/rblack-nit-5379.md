### Changed
- `Sequencer.Pause` now waits for an in-flight regular-tx block creation, and transactions queued after it returns are not sequenced until `Activate`; previously a sequencing turn already past its active check could still sequence them. Delayed-message turns are unaffected.
