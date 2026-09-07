### Internal
- Unquarantine `TestRedisProduceComplex`. Bump miniredis to v2.34.0, whose `XTRIM MINID` compares stream IDs numerically instead of as strings. Complete each test message on the test context so stopping a consumer cannot cancel its `XDel`, and compare consumer-side deliveries as sets, except where no consumer retries, because the package promises at-least-once.
