# xsearch

Instant full-text search for your X (Twitter) archive, from the command line. No daemon, no server.

xsearch imports the archive zip you download from X into a local SQLite database with an FTS5 trigram index, so Japanese and other languages without spaces can be searched by substring, without morphological analysis. A search starts and finishes in a few tens of milliseconds.

## Installation

Download a binary from the [releases page](https://github.com/mattn/xsearch/releases), or build it yourself (cgo and the `sqlite_fts5` build tag are required):

```sh
go install -tags sqlite_fts5 github.com/mattn/xsearch@latest
```

## Usage

First, request your archive from X (Settings → Your account → Download an archive of your data), then import it. The zip is read directly; there is no need to unpack it. An unpacked directory is accepted too.

```sh
xsearch import twitter-YYYY-MM-DD-xxxxxxxx.zip
```

Then search:

```sh
xsearch vim plugin
xsearch '(vim OR emacs) plugin -neovim'
xsearch '"go modules"'
xsearch -- -neovim vim          # put -- before a query that starts with -word
```

Each result is one line, `date<TAB>text<TAB>URL`, so it can be piped into tools like fzf:

```
2025-07-16 12:12	...	https://x.com/<user>/status/<id>
```

### Query syntax

Parsed by [go-searchquery](https://github.com/mattn/go-searchquery), similar to X's search:

| Syntax | Meaning |
|---|---|
| `a b` | both `a` and `b` |
| `a OR b` | `a` or `b` |
| `"a b"` | the phrase `a b` |
| `-a` | not containing `a` |
| `( )` | grouping |

Precedence is `-` > explicit `AND` > `OR` > whitespace, so `a b OR c` means `a AND (b OR c)`, as on X. Matching is case-insensitive and NFKC-normalized (full-width and half-width characters match each other).

### Options

| Flag | Description |
|---|---|
| `-n N` | max results (default 50, 0 = unlimited) |
| `-since DATE` | from date (`YYYY[-MM[-DD]]`) |
| `-until DATE` | to date, inclusive (`YYYY[-MM[-DD]]`) |
| `-no-rt` | exclude retweets |
| `-no-reply` | exclude replies |
| `-deleted` | include deleted tweets |
| `-media` | only posts with attached images/videos |
| `-sort date\|fav\|rt` | sort order (default `date`) |
| `-asc` | ascending order |
| `-json` | output JSON Lines |
| `-color auto\|always\|never` | highlight matched words |
| `-db FILE` | database file |

## Database location

`$XDG_DATA_HOME/xsearch/tweets.db`. If `XDG_DATA_HOME` is unset, `%LOCALAPPDATA%\xsearch\tweets.db` on Windows and `~/.local/share/xsearch/tweets.db` elsewhere. Override it with `-db` or the `XSEARCH_DB` environment variable. Re-running `import` rebuilds the database; the existing one is replaced only after the import succeeds.

## Notes

- t.co links are expanded to their original URLs, and links that only point to attached media are removed.
- Long posts are stored truncated ("…") in the archive, so only the truncated text can be searched.
- A literal `"` cannot be searched for.
- On Windows under WSL, keep the database on the Windows side; SQLite reports `database is locked` when it is opened through `\\wsl$`.

## License

MIT

## Author

Yasuhiro Matsumoto (a.k.a. mattn)
