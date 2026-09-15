### Internal
- Stylus activation on wasm goes through the `programs.activate_v2` host import (resolved by the runner) instead of a stub; the replay-runner test pins the ABI against a mocked host
