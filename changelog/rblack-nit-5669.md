### Fixed
- Feed server no longer drops the first message to a client that connected while the backlog was empty
- Feed server sends messages broadcast between a client's backlog replay and its registration, rather than waiting for the next live message
- Feed server sends a backlog catch-up in bounded chunks instead of one unbounded write
