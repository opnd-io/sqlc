package postgresql

import (
	"sort"
	"strings"

	pg "github.com/sqlc-dev/oliphant"
	"github.com/sqlc-dev/oliphant/parser"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/sqlc-dev/sqlc/internal/sql/ast"
	"github.com/sqlc-dev/sqlc/internal/sql/astutils"
	"github.com/sqlc-dev/sqlc/internal/sql/sqlerr"
)

// Oliphant v0.2.1 implements PostgreSQL 18. Only retry rejected inputs.
// In the parser's private copy, give DO SELECT the grammar of DO UPDATE
// with a single placeholder assignment. This lets the parser handle both
// the index predicate and the action WHERE, including nested expressions.
// Neither the assignment nor the rewritten text is used for code generation.
const selectProxy = "UPDATE SET x=0"
const selectDelta = int32(len(selectProxy) - len("SELECT"))

type conflictSelect struct {
	pos  int32 // byte position of SELECT in the original input
	lock ast.LockClauseStrength
}

type conflictSelects []conflictSelect

func parsePostgresFile(src string) (*parser.ParseFileResult, conflictSelects, error) {
	file, original := parser.ParseFile(src)
	if original == nil {
		return file, nil, nil
	}
	scan, err := pg.Scan(src)
	if err != nil {
		return nil, nil, original
	}
	var toks []*pg.ScanToken
	for _, t := range scan.Tokens {
		if t.Token != pg.Token_SQL_COMMENT && t.Token != pg.Token_C_COMMENT {
			toks = append(toks, t)
		}
	}
	token := func(i int) pg.Token {
		if i >= len(toks) {
			return 0
		}
		return toks[i].Token
	}
	var b strings.Builder
	var actions conflictSelects
	var start int32
	for i, t := range toks {
		if i == 0 || t.Token != pg.Token_SELECT || token(i-1) != pg.Token_DO {
			continue
		}
		j := i + 1
		lock := ast.LockClauseStrengthNone
		if token(j) == pg.Token_FOR {
			j++
			switch {
			case token(j) == pg.Token_UPDATE:
				lock = ast.LockClauseStrengthForUpdate
				j++
			case token(j) == pg.Token_SHARE:
				lock = ast.LockClauseStrengthForShare
				j++
			case token(j) == pg.Token_KEY && token(j+1) == pg.Token_SHARE:
				lock = ast.LockClauseStrengthForKeyShare
				j += 2
			case token(j) == pg.Token_NO && token(j+1) == pg.Token_KEY && token(j+2) == pg.Token_UPDATE:
				lock = ast.LockClauseStrengthForNoKeyUpdate
				j += 3
			default:
				return nil, nil, original
			}
		}
		if token(j) != pg.Token_WHERE && token(j) != pg.Token_RETURNING {
			return nil, nil, original
		}
		actions = append(actions, conflictSelect{t.Start, lock})
		b.WriteString(src[start:t.Start])
		b.WriteString(selectProxy)
		start = t.End
		// Blank only the lock tokens. Retain comments and line breaks.
		for _, word := range toks[i+1 : j] {
			b.WriteString(src[start:word.Start])
			b.WriteString(strings.Repeat(" ", int(word.End-word.Start)))
			start = word.End
		}
	}
	if len(actions) == 0 {
		return nil, nil, original
	}
	b.WriteString(src[start:])
	file, err = parser.ParseFile(b.String())
	if err != nil {
		return nil, nil, original
	}
	if err := actions.restorePositions(file); err != nil {
		return nil, nil, err
	}
	return file, actions, nil
}

// Each substituted keyword adds the same number of bytes. Map the
// placeholder target back to the exact SELECT token, not a column name.
func (actions conflictSelects) offset(pos int32) int32 {
	i := sort.Search(len(actions), func(i int) bool {
		return actions[i].pos+int32(i)*selectDelta+int32(len(selectProxy)) > pos
	})
	pos -= int32(i) * selectDelta
	if i < len(actions) && pos > actions[i].pos {
		return actions[i].pos
	}
	return pos
}

func (actions conflictSelects) restorePositions(file *parser.ParseFileResult) error {
	for _, t := range file.Comments {
		t.Start, t.End = actions.offset(t.Start), actions.offset(t.End)
	}
	for _, s := range file.Stmts {
		end := actions.offset(s.StmtLocation + s.StmtLen)
		s.StmtLocation = actions.offset(s.StmtLocation)
		s.StmtLen = end - s.StmtLocation
	}
	// Oliphant can share subtrees for multi-column assignments. Adjust
	// each node once, including parameters after an earlier statement.
	seen := make(map[protoreflect.ProtoMessage]bool)
	return protorange.Range(file.ProtoReflect(), func(path protopath.Values) error {
		m, ok := path.Index(-1).Value.Interface().(protoreflect.Message)
		if !ok {
			return nil
		}
		if seen[m.Interface()] {
			return protorange.Break
		}
		seen[m.Interface()] = true
		fd := m.Descriptor().Fields().ByName("location")
		if fd != nil && fd.Kind() == protoreflect.Int32Kind && m.Has(fd) {
			pos := int32(m.Get(fd).Int())
			m.Set(fd, protoreflect.ValueOfInt32(actions.offset(pos)))
		}
		return nil
	})
}

func (actions conflictSelects) restore(stmt ast.Node) (int, error) {
	var count int
	var err error
	astutils.Walk(astutils.VisitorFunc(func(node ast.Node) {
		ins, ok := node.(*ast.InsertStmt)
		if !ok || ins.OnConflictClause == nil {
			return
		}
		c := ins.OnConflictClause
		if c.Action != ast.OnConflictActionUpdate || c.TargetList == nil || len(c.TargetList.Items) != 1 {
			return
		}
		pos := int32(c.TargetList.Items[0].Pos())
		i := sort.Search(len(actions), func(i int) bool { return actions[i].pos >= pos })
		if i == len(actions) || actions[i].pos != pos {
			return
		}
		if c.Infer == nil || ins.ReturningList == nil || len(ins.ReturningList.Items) == 0 {
			err = &sqlerr.Error{Message: "ON CONFLICT DO SELECT requires a conflict target and RETURNING", Location: int(pos) + 1}
			return
		}
		c.Action = ast.OnConflictActionSelect
		c.Strength = actions[i].lock
		c.TargetList = nil
		count++
	}), stmt)
	return count, err
}
