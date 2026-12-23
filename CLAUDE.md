# Working agreement

The full project brief is in `docs/MASTER_INSTRUCTION.md`, kept locally and not published. Read the sections relevant to a task before starting it.

- Work one phase at a time, following the roadmap in `README.md`. Do not write application code until the developer has approved the Phase 1 architecture.
- Before a feature: state the business invariant, failure modes, design, and test cases. Then build a small vertical slice.
- Never claim that tests passed, a deployment worked, or a number was measured unless it was actually run. Separate verified from assumed.
- Record significant decisions as ADRs in `docs/adr`.
- Never commit credentials, employer code, or customer data. Never log raw prompts or API keys.
- Do not add infrastructure or abstractions without a demonstrated need.
