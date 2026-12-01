# ADR-0015: Amount bounds are denominated in the Coin of the amount field

ADR-0009 put `min_amount` and `max_amount` "on every order" without pinning their denomination, and the two validation layers drifted apart (audit issue #109 / ISSUE-34): the api validates a market buy's amount purely as a quote value (quote scale), while the exchange compared the same value — a quote-Coin **budget** — against the amount bounds, which are configured and read as base-Coin quantities (they sit beside the lot size, and operator values are base-scale: 0.001 / 50 on BTC/USDT). A 100 USDT market-buy budget was therefore rejected as "above the maximum" of 50 BTC, and a dust budget could pass a base-denominated minimum it should never have been measured against.

**Decision: the amount bounds are base-Coin quantity bounds, and they apply only to orders whose amount is a base quantity** — limit orders (both sides) and market sells. A market buy's amount is a quote-Coin budget, not a base quantity; the base bounds never apply to it. The budget's floor in quote terms is `min_turnover`, checked against the budget at submission (ADR-0009 already assigned market-buy turnover checks to the budget). The definition lives in one place — `validatePlace` in the exchange, which validates authoritatively — and the api layer mirrors the denomination in its fail-fast checks: it validates the budget against the quote scale only, exactly as it always has.

## Considered options

- **Bounds follow the amount field's denomination per kind** (min_amount means 0.001 BTC for a limit order but 0.001 USDT for a market buy): rejected — one config value whose unit flips by order kind is the ambiguity that produced the bug, and an operator cannot reason about a collar whose denomination depends on who is asking.
- **Convert the budget to an expected base quantity at a reference price and apply the base bounds**: rejected — a market buy has no price at submission; any reference price (last trade, best ask) is racy and invents a rejection the member cannot predict from the published rules.

## Consequences

- Market-buy budgets are bounded below by `min_turnover` and above only by the member's frozen balance; there is no max-budget collar. An operator who needs one gets it by lowering `min_turnover`'s counterpart deliberately, in a future config field denominated in the quote Coin — not by reusing the base bounds.
- Pinned by table-driven tests at both layers: the exchange's `validatePlace` (market-buy budgets ignore the base bounds, base-quantity amounts respect them) and the api's `validatePlaceAmounts` (budgets are measured in quote terms — quote scale, not base precision).
