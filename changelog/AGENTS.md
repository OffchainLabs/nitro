# AGENTS.md

Guidance for writing changelog fragments.

```
### <Section>
- <What the change means to someone reading release notes>
```

- One new file per PR, named `<author>-<issue-or-slug>.md`. Never edit an existing fragment.
- Ignore the fragments already here. They predate this guidance.
- One bullet per PR, in any section, under 100 characters. No mechanism, no detail.
- Extra bullets only for configuration items and metrics: one per added, changed, or removed item. Backtick their names.
- Sections: `Security`, `Configuration`, `Added`, `Changed`, `Deprecated`, `Removed`, `Fixed`, `Internal`, `Ignored`.
- `Configuration`: configuration items.
- `Internal`: major features not yet released.
- `Ignored`: CI or docs changes.
