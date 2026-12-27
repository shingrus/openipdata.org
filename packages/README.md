# Client packages

Two small clients, both named `openipdata`: `npm/` (npm) and `python/` (PyPI). Each downloads the MMDB files of the release `latest`, looks addresses up in them and calls the JSON API.

The owner publishes them by hand, like the listing in `mcp/`. There is no CI for them. Test first, and raise the version for every release (`npm/package.json`, `python/openipdata/__init__.py`).

npm:

    cd packages/npm
    npm install
    npm test
    npm publish

PyPI (`pip install build twine pytest` once, in a virtual environment):

    cd packages/python
    pip install -e .
    python -m pytest
    rm -rf dist
    python -m build
    twine upload dist/*

The fixtures in `*/test*/fixtures/` are copies of `site/testdata/lookup-geo.mmdb` and `lookup-asn.mmdb`.
