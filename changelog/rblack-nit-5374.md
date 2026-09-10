### Fixed
- Hold sequencing while the consensus DB is still empty instead of rejecting every transaction submitted before the init message arrives from the parent chain.

### Internal
- Unquarantine `TestSimpleL3`.
