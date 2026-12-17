package postgresql

import (
	"strings"
	"testing"

	"github.com/sqlc-dev/sqlc/internal/sql/ast"
	"github.com/sqlc-dev/sqlc/internal/sql/astutils"
)

func TestConflictSelect(t *testing.T) {
	p := NewParser()
	for _, lock := range []string{"", " FOR UPDATE", " FOR NO KEY UPDATE", " FOR SHARE", " FOR KEY SHARE"} {
		sql := "INSERT INTO t (k) VALUES ($1) ON CONFLICT (k) WHERE active DO SELECT" + lock + " WHERE enabled = $2 RETURNING id"
		stmts, err := p.Parse(strings.NewReader(sql))
		if err != nil {
			t.Fatal(err)
		}
		ins := stmts[0].Raw.Stmt.(*ast.InsertStmt)
		c := ins.OnConflictClause
		if c.Action != ast.OnConflictActionSelect || c.TargetList != nil || c.Infer.WhereClause == nil || c.WhereClause == nil {
			t.Fatalf("unexpected conflict clause: %+v", c)
		}
		formatted := strings.Join(strings.Fields(ast.Pretty(ins, p, 200)), " ")
		if !strings.Contains(formatted, "DO SELECT"+lock+" WHERE") {
			t.Errorf("lost lock or WHERE in %q", formatted)
		}
	}
}

func TestConflictSelectSourcePositions(t *testing.T) {
	const src = `-- name: GetOrCreate :one
WITH chosen AS (
    INSERT INTO t(k) VALUES ('☃ DO SELECT')
    ON CONFLICT ON CONSTRAINT t_key DO /* action */ sElEcT FOR /* lock */ KEY SHARE
    WHERE active = $1 RETURNING id
) SELECT * FROM chosen;
-- name: Other :one
INSERT INTO t(k) VALUES ($2) ON CONFLICT(k) DO SELECT RETURNING $3;
-- name: Update :one
INSERT INTO t(k) VALUES ($4) ON CONFLICT(k) DO UPDATE SET x=0 RETURNING $5;
SELECT $$DO SELECT FOR UPDATE$$, $6;`
	file, err := NewParser().ParseFile(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(file.Stmts) != 4 || len(file.Comments) != 5 {
		t.Fatalf("got %d statements and %d comments", len(file.Stmts), len(file.Comments))
	}
	for _, c := range file.Comments {
		if src[c.Start:c.End] != c.Text {
			t.Errorf("bad comment span %+v", c)
		}
	}
	params, selects, updates := 0, 0, 0
	for _, s := range file.Stmts {
		if src[s.Raw.StmtLocation+s.Raw.StmtLen] != ';' {
			t.Errorf("bad statement boundary: %+v", s.Raw)
		}
		astutils.Walk(astutils.VisitorFunc(func(n ast.Node) {
			switch v := n.(type) {
			case *ast.ParamRef:
				params++
				if src[v.Location] != '$' {
					t.Errorf("bad position for parameter %d: %d", v.Number, v.Location)
				}
			case *ast.OnConflictClause:
				switch v.Action {
				case ast.OnConflictActionSelect:
					selects++
				case ast.OnConflictActionUpdate:
					updates++
				}
			}
		}), s.Raw.Stmt)
	}
	if params != 6 || selects != 2 || updates != 1 {
		t.Fatalf("got %d parameters, %d selects and %d updates", params, selects, updates)
	}
}

func TestInvalidConflictSelect(t *testing.T) {
	for _, tail := range []string{
		"DO SELECT RETURNING id",
		"(k) DO SELECT",
		"(k) DO SELECT WHERE active",
		"(k) DO SELECT FOR KEY UPDATE RETURNING id",
		"(k) DO SELECT FOR UPDATE SKIP LOCKED RETURNING id",
		"(k) DO SELECT SET k=0 RETURNING id",
		"(k) DO SELECT WHERE RETURNING id",
	} {
		if _, err := NewParser().Parse(strings.NewReader("INSERT INTO t(k) VALUES ($1) ON CONFLICT " + tail)); err == nil {
			t.Errorf("accepted %s", tail)
		}
	}
}
