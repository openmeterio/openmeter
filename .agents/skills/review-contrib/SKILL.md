---
name: review-contrib
description: Review an open-source contributor PR for a maintainer deciding whether to merge it. Assess the issue, the value of the proposed change, and the correctness and quality of the implementation.
---

# Review a contributor PR

**Is the issue valid?** Read the report and discussion. Establish what happens to a user on a supported path, under what conditions, and whether it still happens. A report can accurately describe a symptom and misidentify its cause or severity. Use the current behavior, domain intent, and relevant changes since the report to form your own judgment.

Judge the contributor’s expected behavior as critically as the implementation. A failing test only settles what the code does. The reviewer still has to decide whether the expectation is right.

**Is this a change we want?** Follow the affected operation far enough to explain what the patch improves, what work remains, and what complexity maintainers take on. Read a cited FIXME in context. Compare the proposal with the simplest plausible alternative, including leaving things alone. A partial fix can earn its place through a worthwhile improvement of its own.

For performance claims, ask what was measured and whether it supports the claimed benefit. Fewer SQL statements in a test suite establish a change in query count. Their effect on request latency or database load depends on the cost of those statements and how often the affected path runs. Give representative measurements their due and say when production impact is unknown.

**Would we maintain this implementation?** Review correctness, tests, and style. Consider real callers, especially when a local fix changes shared behavior. Use the PR discussion, CI, and focused validation to settle material questions. Check that the tests would catch the reported problem and allow other valid implementations. Call out comments that turn assumptions into rules, helpers that obscure simple code, and test scaffolding that costs more to maintain than the behavior warrants. Point to the specific code and explain the consequence.

**What should the maintainer do?** Lead with a recommendation and the reason that decides it. Distinguish a valid issue from a patch worth merging. Before requesting changes, ask whether fixing every review finding would make you want the PR. If the approach still falls short, recommend declining it and explain why. If evidence is the deciding factor, name the observation that would change your judgment. Keep findings actionable, link the evidence, and keep the review in chat unless asked to publish it.

**When replying on the PR**, speak directly to the contributor in the maintainer's voice. A quick thanks is fine. Say what you're doing and why, using the words you'd use with a teammate. If one sentence about the contract explains the decision, stop there. When several things drove the decision, give the specifics that matter, such as which input fails or who else uses the changed code. Leave out the walkthrough of how you reached the conclusion unless the contributor needs it to understand the call. Ask for more work only if the answer could change the decision.
