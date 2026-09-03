### Internal
- CI: drop the `type=gha` layer cache from the nitro-node-dev docker build; the `mode=max` cache export added ~35 min per build (some hit the 60 min timeout).
