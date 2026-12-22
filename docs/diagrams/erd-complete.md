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

How: mermaid-cli (`mmdc`, 11.17.1 for the current SVG) with the system Chrome
(a puppeteer config naming its `executablePath`, `PUPPETEER_SKIP_DOWNLOAD=1`).
Stock Mermaid names the two special nodes and the three edges it draws for a
self-loop after the node alone (`nodeId + "---" + nodeId + "---1"`,
`nodeId + "-cyclic-special-1"`), so every loop of one node shares them and
all but one vanish. In a copy of the installed `mermaid/dist/mermaid.js`,
put the loop's edge id in their place (`nodeId + "---" + edge.id + "---1"`,
`edge.id + "-cyclic-special-1"`, and the same for `---2`, `-mid` and the
three `setEdge` names). The rendering must then hold six loop edges
(`my-svg-id_entity-sessions-…` twice, `my-svg-id_entity-runs-…` four times)
and their six labels.

The [overview, conventions and glossary](README.md) explain the notation.
