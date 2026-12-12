# Changelog archives

The release notes of earlier majors, moved out of the root
[CHANGELOG.md](../../CHANGELOG.md) by the regenerator (`task changelog:gen`),
because GitHub stops rendering markdown past 512 KB:

- [v0.x](archive/v0.md)
- [v1.x](archive/v1.md)
- [v2.x](archive/v2.md)

The `vN.md` files beside this README are the docs site's page stubs for those
archives: frontmatter only. The site renders each archive from `archive/`
through `docs/.vitepress/changelog-inert.mjs`, outside the VitePress pipeline,
because the archived text comes from commit subjects and bodies.
