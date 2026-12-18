# The complete ERD — every collection, one diagram

The whole Mongo data model in a single entity-relationship diagram: every collection plus the marked non-Mongo participants, and every relationship the per-page diagrams draw — consolidated, no attributes. The per-entity detail (keys, value sets, indexes, twins) lives in the six data-model pages; this page answers "what relates to what" at a glance, and its Mermaid source, `erd-complete.mmd` next to this page, is kept in step with them by hand.

The rendered SVG lives next to this page: [erd-complete.svg](erd-complete.svg).
Open it in a browser tab of its own for the full size — it is a vector image,
so it stays crisp at any zoom and the page scrolls natively.

![Complete database diagram including sessions, MFA and credential acts](erd-complete.svg)

Render `erd-complete.mmd` with Mermaid after each change. Keep the SVG here and
the copy in `docs/public/diagrams/` identical. Check the labels of each loop
on `sessions` and `runs`. Dagre in Mermaid can reuse the same edge identifier
for several loops on one node. The current rendering gives each loop its
own edge identifier so that all six labels remain visible.

The [overview, conventions and glossary](README.md) explain the notation.
