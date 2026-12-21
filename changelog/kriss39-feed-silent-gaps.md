### Fixed
- Feed server now disconnects a client that could not be sent one message of a multi-message broadcast, even if the later messages could be sent to it, instead of letting it silently miss that message.
