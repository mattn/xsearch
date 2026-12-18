package main

import (
	"archive/zip"
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-searchquery"
	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/text/unicode/norm"
)

const schema = `
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT);
CREATE TABLE IF NOT EXISTS tweets(
  id INTEGER PRIMARY KEY,
  created_at INTEGER NOT NULL,
  text TEXT NOT NULL,
  norm TEXT NOT NULL,
  is_rt INTEGER NOT NULL,
  is_reply INTEGER NOT NULL,
  deleted INTEGER NOT NULL,
  fav INTEGER NOT NULL,
  rt INTEGER NOT NULL,
  media INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS tweets_created_at ON tweets(created_at);
CREATE VIRTUAL TABLE IF NOT EXISTS tweets_fts USING fts5(
  norm, content='tweets', content_rowid='id', tokenize='trigram'
);
`

func usage() {
	fmt.Fprint(os.Stderr, `usage:
  xsearch import [-db FILE] ARCHIVE.zip|ARCHIVE_DIR
  xsearch [-db FILE] [-n N] [-since DATE] [-until DATE] [-no-rt] [-no-reply] [-deleted] [-sort date|fav|rt] [-asc] [-json] [-media] [-color auto|always|never] [WORD...]

Query syntax (go-searchquery): words are ANDed; OR, (grouping),
"phrase" and -word (exclusion) are supported, e.g.
  xsearch '(vim OR emacs) plugin -neovim'
Put -- before a query starting with -word: xsearch -- -neovim vim
Words of 3+ chars use the FTS5 trigram index; shorter ones fall back to LIKE.
`)
	os.Exit(2)
}

func defaultDB() string {
	if v := os.Getenv("XSEARCH_DB"); v != "" {
		return v
	}
	dir := os.Getenv("XDG_DATA_HOME")
	if dir == "" && runtime.GOOS == "windows" {
		// Local, not Roaming: the database is ~200MB and can be rebuilt.
		dir = os.Getenv("LOCALAPPDATA")
	}
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dir, "xsearch", "tweets.db")
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "import" {
		if err := cmdImport(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "xsearch:", err)
			os.Exit(1)
		}
		return
	}
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "search" {
		args = args[1:]
	}
	if err := cmdSearch(args); err != nil {
		fmt.Fprintln(os.Stderr, "xsearch:", err)
		os.Exit(1)
	}
}

// normalize makes text and queries comparable: NFKC folds full/half width,
// lower-casing folds ASCII case.
func normalize(s string) string {
	return strings.ToLower(norm.NFKC.String(s))
}

// ---------- import ----------

type tweetJSON struct {
	ID                string `json:"id_str"`
	CreatedAt         string `json:"created_at"`
	FullText          string `json:"full_text"`
	FavoriteCount     string `json:"favorite_count"`
	RetweetCount      string `json:"retweet_count"`
	InReplyToStatusID string `json:"in_reply_to_status_id_str"`
	Entities          struct {
		URLs []struct {
			URL         string `json:"url"`
			ExpandedURL string `json:"expanded_url"`
		} `json:"urls"`
	} `json:"entities"`
	ExtendedEntities struct {
		Media []struct {
			URL string `json:"url"`
		} `json:"media"`
	} `json:"extended_entities"`
}

type archive interface {
	Glob(pattern string) ([]string, error)
	Open(name string) (io.ReadCloser, error)
	Close() error
}

type zipArchive struct{ r *zip.ReadCloser }

func (a zipArchive) Glob(p string) ([]string, error) { return fs.Glob(a.r, p) }
func (a zipArchive) Open(n string) (io.ReadCloser, error) {
	return a.r.Open(n)
}
func (a zipArchive) Close() error { return a.r.Close() }

type dirArchive struct{ fsys fs.FS }

func (a dirArchive) Glob(p string) ([]string, error) { return fs.Glob(a.fsys, p) }
func (a dirArchive) Open(n string) (io.ReadCloser, error) {
	return a.fsys.Open(n)
}
func (a dirArchive) Close() error { return nil }

func openArchive(p string) (archive, error) {
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return dirArchive{os.DirFS(p)}, nil
	}
	r, err := zip.OpenReader(p)
	if err != nil {
		return nil, err
	}
	return zipArchive{r}, nil
}

// readYTD streams a "window.YTD.xxx.partN = [ {key: {...}}, ... ]" file.
func readYTD(r io.Reader, key string, fn func(*tweetJSON) error) error {
	br := bufio.NewReaderSize(r, 1<<20)
	if _, err := br.ReadString('='); err != nil {
		return fmt.Errorf("missing YTD header: %w", err)
	}
	dec := json.NewDecoder(br)
	if _, err := dec.Token(); err != nil { // [
		return err
	}
	for dec.More() {
		var item map[string]json.RawMessage
		if err := dec.Decode(&item); err != nil {
			return err
		}
		raw, ok := item[key]
		if !ok {
			continue
		}
		var t tweetJSON
		if err := json.Unmarshal(raw, &t); err != nil {
			return err
		}
		if err := fn(&t); err != nil {
			return err
		}
	}
	return nil
}

func cmdImport(args []string) error {
	fset := flag.NewFlagSet("import", flag.ExitOnError)
	dbPath := fset.String("db", defaultDB(), "database file")
	fset.Usage = usage
	fset.Parse(args)
	if fset.NArg() != 1 {
		usage()
	}
	ar, err := openArchive(fset.Arg(0))
	if err != nil {
		return err
	}
	defer ar.Close()

	username, err := readUsername(ar)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(*dbPath), 0o755); err != nil {
		return err
	}
	tmp := *dbPath + ".tmp"
	os.Remove(tmp)
	db, err := sql.Open("sqlite3", "file:"+tmp+"?_journal_mode=OFF&_synchronous=OFF")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO tweets(id, created_at, text, norm, is_rt, is_reply, deleted, fav, rt, media) VALUES (?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	sources := []struct {
		glob, key string
		deleted   bool
	}{
		{"data/tweets*.js", "tweet", false},
		{"data/community-tweet*.js", "tweet", false},
		{"data/deleted-tweets*.js", "tweet", true},
	}
	total := 0
	for _, src := range sources {
		names, err := ar.Glob(src.glob)
		if err != nil {
			return err
		}
		sort.Strings(names)
		for _, name := range names {
			n := 0
			rc, err := ar.Open(name)
			if err != nil {
				return err
			}
			err = readYTD(rc, src.key, func(t *tweetJSON) error {
				n++
				return insertTweet(stmt, t, src.deleted)
			})
			rc.Close()
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			fmt.Fprintf(os.Stderr, "%s: %d\n", name, n)
			total += n
		}
	}
	if _, err := tx.Exec(`INSERT INTO tweets_fts(tweets_fts) VALUES('rebuild')`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO meta VALUES('username', ?)`, username); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := db.Exec(`INSERT INTO tweets_fts(tweets_fts) VALUES('optimize')`); err != nil {
		return err
	}
	if _, err := db.Exec(`VACUUM`); err != nil {
		return err
	}
	db.Close()
	if err := os.Rename(tmp, *dbPath); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "imported %d tweets of @%s into %s\n", total, username, *dbPath)
	return nil
}

func readUsername(ar archive) (string, error) {
	rc, err := ar.Open("data/account.js")
	if err != nil {
		return "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return "", err
	}
	i := strings.IndexByte(string(b), '=')
	if i < 0 {
		return "", errors.New("account.js: missing YTD header")
	}
	var acc []struct {
		Account struct {
			Username string `json:"username"`
		} `json:"account"`
	}
	if err := json.Unmarshal(b[i+1:], &acc); err != nil {
		return "", err
	}
	if len(acc) == 0 {
		return "", errors.New("account.js: empty")
	}
	return acc[0].Account.Username, nil
}

func insertTweet(stmt *sql.Stmt, t *tweetJSON, deleted bool) error {
	id, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("bad id %q", t.ID)
	}
	ct, err := time.Parse(time.RubyDate, t.CreatedAt)
	if err != nil {
		return fmt.Errorf("tweet %s: %w", t.ID, err)
	}
	text := t.FullText
	for _, u := range t.Entities.URLs {
		if u.URL != "" && u.ExpandedURL != "" {
			text = strings.ReplaceAll(text, u.URL, u.ExpandedURL)
		}
	}
	// t.co links pointing to attached media add nothing searchable.
	for _, m := range t.ExtendedEntities.Media {
		if m.URL != "" {
			text = strings.TrimSpace(strings.ReplaceAll(text, m.URL, ""))
		}
	}
	text = html.UnescapeString(text)
	fav, _ := strconv.Atoi(t.FavoriteCount)
	rt, _ := strconv.Atoi(t.RetweetCount)
	_, err = stmt.Exec(id, ct.Unix(), text, normalize(text),
		b2i(strings.HasPrefix(t.FullText, "RT @")),
		b2i(t.InReplyToStatusID != ""),
		b2i(deleted), fav, rt, len(t.ExtendedEntities.Media))
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------- search ----------

func parseDate(s string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02", "2006-01", "2006"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("bad date %q (use YYYY, YYYY-MM or YYYY-MM-DD)", s)
}

// untilEnd turns "2020" into the start of 2021, "2020-05" into 2020-06-01, etc.
func untilEnd(s string, t time.Time) time.Time {
	switch strings.Count(s, "-") {
	case 0:
		return t.AddDate(1, 0, 0)
	case 1:
		return t.AddDate(0, 1, 0)
	}
	return t.AddDate(0, 0, 1)
}

func ftsPhrase(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func likePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(s) + "%"
}

// queryCond turns a parsed query into an SQL condition on tweets t. Terms of
// 3+ characters use the trigram FTS index; shorter ones, which trigram cannot
// index, fall back to LIKE on the normalized text.
func queryCond(node searchquery.Node) (string, []any) {
	switch n := node.(type) {
	case *searchquery.TermNode:
		if utf8.RuneCountInString(n.Phrase) >= 3 {
			return "t.id IN (SELECT rowid FROM tweets_fts WHERE tweets_fts MATCH ?)", []any{ftsPhrase(n.Phrase)}
		}
		return `t.norm LIKE ? ESCAPE '\'`, []any{likePattern(n.Phrase)}
	case *searchquery.AndNode:
		l, lp := queryCond(n.Left)
		r, rp := queryCond(n.Right)
		return "(" + l + " AND " + r + ")", append(lp, rp...)
	case *searchquery.OrNode:
		l, lp := queryCond(n.Left)
		r, rp := queryCond(n.Right)
		return "(" + l + " OR " + r + ")", append(lp, rp...)
	case *searchquery.NotNode:
		c, cp := queryCond(n.Child)
		return "NOT " + c, cp
	}
	return "1", nil
}

// positiveTerms collects the terms to highlight: those not under an exclusion.
func positiveTerms(node searchquery.Node, neg bool, acc []string) []string {
	switch n := node.(type) {
	case *searchquery.TermNode:
		if !neg {
			acc = append(acc, n.Phrase)
		}
	case *searchquery.AndNode:
		acc = positiveTerms(n.Right, neg, positiveTerms(n.Left, neg, acc))
	case *searchquery.OrNode:
		acc = positiveTerms(n.Right, neg, positiveTerms(n.Left, neg, acc))
	case *searchquery.NotNode:
		acc = positiveTerms(n.Child, !neg, acc)
	}
	return acc
}

func cmdSearch(args []string) error {
	fset := flag.NewFlagSet("xsearch", flag.ExitOnError)
	dbPath := fset.String("db", defaultDB(), "database file")
	limit := fset.Int("n", 50, "max results (0 = unlimited)")
	since := fset.String("since", "", "from date (YYYY[-MM[-DD]])")
	until := fset.String("until", "", "to date, inclusive (YYYY[-MM[-DD]])")
	noRT := fset.Bool("no-rt", false, "exclude retweets")
	noReply := fset.Bool("no-reply", false, "exclude replies")
	withDeleted := fset.Bool("deleted", false, "include deleted tweets")
	sortBy := fset.String("sort", "date", "sort by date, fav or rt")
	asc := fset.Bool("asc", false, "ascending order")
	color := fset.String("color", "auto", "highlight: auto, always or never")
	asJSON := fset.Bool("json", false, "output JSON Lines")
	onlyMedia := fset.Bool("media", false, "only posts with attached images/videos")
	fset.Usage = usage
	fset.Parse(args)

	switch *color {
	case "auto", "always", "never":
	default:
		return fmt.Errorf("bad -color %q", *color)
	}
	if _, err := os.Stat(*dbPath); err != nil {
		return fmt.Errorf("%s not found; run `xsearch import ARCHIVE.zip` first", *dbPath)
	}
	db, err := sql.Open("sqlite3", "file:"+*dbPath+"?mode=ro&_query_only=1")
	if err != nil {
		return err
	}
	defer db.Close()

	var username string
	db.QueryRow(`SELECT value FROM meta WHERE key='username'`).Scan(&username)

	var (
		where   []string
		params  []any
		hilight []string
	)
	if q := strings.TrimSpace(strings.Join(fset.Args(), " ")); q != "" {
		ast, err := searchquery.NewParser(q, searchquery.WithLookup(normalize)).Parse()
		if err != nil {
			return fmt.Errorf("bad query %q: %w", q, err)
		}
		cond, ps := queryCond(ast)
		where = append(where, cond)
		params = append(params, ps...)
		hilight = positiveTerms(ast, false, nil)
	}
	if *since != "" {
		t, err := parseDate(*since)
		if err != nil {
			return err
		}
		where = append(where, "t.created_at >= ?")
		params = append(params, t.Unix())
	}
	if *until != "" {
		t, err := parseDate(*until)
		if err != nil {
			return err
		}
		where = append(where, "t.created_at < ?")
		params = append(params, untilEnd(*until, t).Unix())
	}
	if *noRT {
		where = append(where, "t.is_rt = 0")
	}
	if *noReply {
		where = append(where, "t.is_reply = 0")
	}
	if *onlyMedia {
		where = append(where, "t.media > 0")
	}
	if !*withDeleted {
		where = append(where, "t.deleted = 0")
	}
	order := map[string]string{"date": "t.created_at", "fav": "t.fav", "rt": "t.rt"}[*sortBy]
	if order == "" {
		return fmt.Errorf("bad -sort %q", *sortBy)
	}
	dir := "DESC"
	if *asc {
		dir = "ASC"
	}
	q := "SELECT t.id, t.created_at, t.text, t.fav, t.rt, t.is_rt, t.is_reply, t.deleted, t.media FROM tweets t"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY " + order + " " + dir + ", t.id " + dir
	if *limit > 0 {
		q += " LIMIT " + strconv.Itoa(*limit)
	}

	rows, err := db.Query(q, params...)
	if err != nil {
		return err
	}
	defer rows.Close()

	useColor := !*asJSON && (*color == "always" || (*color == "auto" && isTTY(os.Stdout)))
	if username == "" {
		username = "i/web"
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	nl := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")
	for rows.Next() {
		var (
			id, ts                 int64
			text                   string
			fav, rt, media         int
			isRT, isReply, deleted bool
		)
		if err := rows.Scan(&id, &ts, &text, &fav, &rt, &isRT, &isReply, &deleted, &media); err != nil {
			return err
		}
		url := "https://x.com/" + path.Clean(username) + "/status/" + strconv.FormatInt(id, 10)
		if *asJSON {
			if err := enc.Encode(jsonTweet{
				ID: strconv.FormatInt(id, 10), CreatedAt: time.Unix(ts, 0).Format(time.RFC3339),
				Text: text, URL: url, Fav: fav, RT: rt,
				IsRT: isRT, IsReply: isReply, Deleted: deleted, Media: media,
			}); err != nil {
				return err
			}
			continue
		}
		text = nl.Replace(text)
		date := time.Unix(ts, 0).Format("2006-01-02 15:04")
		if useColor {
			text = highlight(text, hilight)
			date = "\x1b[32m" + date + "\x1b[0m"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", date, text, url)
	}
	return rows.Err()
}

type jsonTweet struct {
	ID        string `json:"id"`
	CreatedAt string `json:"created_at"`
	Text      string `json:"text"`
	URL       string `json:"url"`
	Fav       int    `json:"fav"`
	RT        int    `json:"rt"`
	IsRT      bool   `json:"is_rt"`
	IsReply   bool   `json:"is_reply"`
	Deleted   bool   `json:"deleted"`
	Media     int    `json:"media"`
}

// highlight colors the parts of text that match terms. terms are already
// normalized, so matching is done on normalize(text) segment by segment and
// each match is mapped back to the original bytes; this way "Ｖｉｍ" in the
// text is highlighted for the term "vim".
func highlight(text string, terms []string) string {
	if len(terms) == 0 {
		return text
	}
	var (
		nb     strings.Builder
		starts []int // original start offset of the segment for each normalized byte
		ends   []int // original end offset of the segment for each normalized byte
		it     norm.Iter
	)
	it.InitString(norm.NFKC, text)
	for !it.Done() {
		start := it.Pos()
		seg := strings.ToLower(string(it.Next()))
		end := it.Pos()
		nb.WriteString(seg)
		for range len(seg) {
			starts = append(starts, start)
			ends = append(ends, end)
		}
	}
	ns := nb.String()

	mark := make([]bool, len(text)+1) // mark[i]: byte i of text is highlighted
	for _, t := range terms {
		if t == "" {
			continue
		}
		for off := 0; off < len(ns); {
			i := strings.Index(ns[off:], t)
			if i < 0 {
				break
			}
			ms, me := off+i, off+i+len(t)
			for j := starts[ms]; j < ends[me-1]; j++ {
				mark[j] = true
			}
			off = me
		}
	}

	var b strings.Builder
	on := false
	for i := 0; i < len(text); i++ {
		if mark[i] != on {
			on = mark[i]
			if on {
				b.WriteString("\x1b[1;31m")
			} else {
				b.WriteString("\x1b[0m")
			}
		}
		b.WriteByte(text[i])
	}
	if on {
		b.WriteString("\x1b[0m")
	}
	return b.String()
}

func isTTY(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}
