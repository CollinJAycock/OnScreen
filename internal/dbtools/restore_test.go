package dbtools

import (
	"bufio"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

// replay reads a data section through a small buffer, so that lines are longer
// than it, and returns what the database would have been sent.
func replay(script string) (statements, rows []string, err error) {
	err = readData(bufio.NewReaderSize(strings.NewReader(script), 16),
		func(sql string) error {
			statements = append(statements, sql)
			return nil
		},
		func(sql string, r io.Reader) error {
			b, err := io.ReadAll(r)
			statements, rows = append(statements, sql), append(rows, string(b))
			return err
		})
	return statements, rows, err
}

func TestReadData(t *testing.T) {
	long := strings.Repeat("0123456789abcde", 40)
	script := strings.Join([]string{
		`--`, `-- PostgreSQL database dump`, `--`, ``, `\restrict abc`,
		`SET statement_timeout = 0;`,
		`SET transaction_timeout = 0;`,
		`SELECT pg_catalog.set_config('search_path', '', false);`,
		`-- Data for Name: a; Type: TABLE DATA`,
		`COPY public.a (id, t) FROM stdin;`,
		`1	short`, `2	` + long, `3	\\.`, `4	a line of 13.`, `5	two\nlines\r`, ``, `\.`, ``,
		`COPY public.empty (id) FROM stdin;`, `\.`, ``,
		`SELECT pg_catalog.setval('public.a_id_seq', 5, true);`,
		`\unrestrict abc`, ``,
	}, "\n")
	want := "1\tshort\n2\t" + long + "\n3\t\\\\.\n4\ta line of 13.\n5\ttwo\\nlines\\r\n\n"
	for name, script := range map[string]string{
		"as written":                script,
		"through a Windows console": strings.ReplaceAll(script, "\n", "\r\n"),
		"without a last line's end": strings.TrimRight(script, "\n"),
	} {
		t.Run(name, func(t *testing.T) {
			statements, rows, err := replay(script)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(rows, []string{want, ""}) {
				t.Errorf("rows:\n%q\nwant\n%q", rows, want)
			}
			if !slices.Equal(statements, []string{
				`SET statement_timeout = 0;`,
				`SELECT pg_catalog.set_config('search_path', '', false);`,
				`COPY public.a (id, t) FROM stdin;`,
				`COPY public.empty (id) FROM stdin;`,
				`SELECT pg_catalog.setval('public.a_id_seq', 5, true);`,
			}) {
				t.Errorf("statements: %q", statements)
			}
		})
	}
}

// A line that just doesn't fit the buffer, with its \r on one side and its \n
// on the other.
func TestReadData_LineEndAcrossTheBuffer(t *testing.T) {
	for n := 10; n < 40; n++ {
		row := strings.Repeat("x", n)
		_, rows, err := replay("COPY public.a (t) FROM stdin;\r\n" + row + "\r\n\\.\r\n")
		if err != nil || len(rows) != 1 || rows[0] != row+"\n" {
			t.Errorf("%d characters: %q %v", n, rows, err)
		}
	}
}

func TestReadData_Refuses(t *testing.T) {
	for name, script := range map[string]string{
		"rows without an end":         "COPY public.a (id) FROM stdin;\n1\n2\n",
		"a file that ends in a row":   "COPY public.a (id) FROM stdin;\n1\n2",
		"a backup made with inserts":  "INSERT INTO public.a VALUES (1);\n",
		"a statement over two lines":  "SELECT pg_catalog.setval('public.a_id_seq',\n5, true);\n",
		"commands to psql in between": "\\! echo hello\n",
	} {
		t.Run(name, func(t *testing.T) {
			if statements, _, err := replay(script); !errors.Is(err, ErrBadArchive) {
				t.Errorf("%v, after %q", err, statements)
			}
		})
	}
}

// What the database says counts, not that its rows weren't read to the end.
func TestReadData_ARefusedTable(t *testing.T) {
	refused := errors.New("no such table")
	err := readData(bufio.NewReader(strings.NewReader("COPY public.a (id) FROM stdin;\n1\n\\.\n")),
		func(string) error { return nil }, func(string, io.Reader) error { return refused })
	if !errors.Is(err, refused) || errors.Is(err, ErrBadArchive) {
		t.Error(err)
	}
}
