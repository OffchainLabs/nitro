### Fixed
- CI reruns a leg's failed tests itself when gotestsum's panic guard refuses to, so a flake alongside any output line starting with `panic: ` no longer fails the leg
