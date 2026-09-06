### Fixed
- Feed server no longer drops the first message to a client that connected while the backlog was empty, and now sends messages broadcast between a client's backlog replay and its registration instead of waiting for the next live message.
- Feed server no longer panics when a client's backlog catch-up range spans a pruned head and an empty tail segment, and now sends that catch-up in bounded chunks instead of one unbounded write.
