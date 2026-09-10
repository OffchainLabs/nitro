### Fixed
- Feed server no longer drops the first message to a client that connected while the backlog was empty
- Feed server sends messages broadcast between a client's backlog replay and its registration, rather than waiting for the next live message
- Feed server no longer panics when a client's catch-up range spans a pruned head and an empty tail segment
- Feed server sends a backlog catch-up in bounded chunks instead of one unbounded write
