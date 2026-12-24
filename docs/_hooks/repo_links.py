"""MkDocs hook: links to files of the repository, and pages made from them.

The pages in docs/ are also read on GitHub, so they link to source files with
normal relative paths, like ``../collector/config.yaml``. On the built site
that file is not a page. This hook turns such a link into a link to the file
on GitHub, when the file exists. A link to a missing file is left alone, so
``mkdocs build --strict`` still reports it.

A page with ``include_file: CHANGELOG.md`` in its front matter shows that file
from the root of the repository, with its links fixed the same way.
"""

from __future__ import annotations

import posixpath
import re
from pathlib import Path

_LINK = re.compile(r"(\]\()([^)\s]+)(\))")
_FENCE = re.compile(r"^\s*(```|~~~)")


def _rewrite(target: str, from_dir: str, page_dir: str, repo: Path, base: str) -> str:
    """target is relative to from_dir. Both dirs are relative to the repository."""
    if "://" in target or target.startswith(("#", "/", "mailto:")):
        return target
    path, _, anchor = target.partition("#")
    rel = posixpath.normpath(posixpath.join(from_dir, path))
    if rel.startswith("docs/"):
        if from_dir == page_dir:
            return target  # MkDocs checks it
        new = posixpath.relpath(rel, page_dir)
    else:
        full = repo / rel
        if rel.startswith("..") or not full.exists():
            return target
        new = f"{base}/{'tree' if full.is_dir() else 'blob'}/main/{rel}"
    return f"{new}#{anchor}" if anchor else new


def on_page_markdown(markdown, page, config, files):
    base = (config.get("repo_url") or "").rstrip("/")
    docs = Path(config["docs_dir"]).resolve()
    repo = docs.parent
    page_dir = posixpath.normpath(posixpath.join("docs", posixpath.dirname(page.file.src_uri)))
    from_dir = page_dir

    include = page.meta.get("include_file")
    if include:
        markdown = (repo / include).read_text(encoding="utf-8")
        from_dir = posixpath.dirname(include) or "."

    out = []
    in_fence = False
    for line in markdown.split("\n"):
        if _FENCE.match(line):
            in_fence = not in_fence
        elif not in_fence:
            line = _LINK.sub(
                lambda m: m.group(1) + _rewrite(m.group(2), from_dir, page_dir, repo, base) + m.group(3),
                line,
            )
        out.append(line)
    return "\n".join(out)


def on_serve(server, config, builder):
    # Rebuild when an included file changes, too.
    for name in ("CHANGELOG.md", "RELEASING.md"):
        server.watch(str(Path(config["docs_dir"]).parent / name))
    return server
