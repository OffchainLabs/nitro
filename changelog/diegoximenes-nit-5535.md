### Fixed
- Clear zombie entries when the state journal is reset, preventing zombie counts from leaking across transactions and causing `Finalise` to skip deleting empty accounts.
