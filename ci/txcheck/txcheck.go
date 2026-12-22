// Package txcheck finds slow work inside a transaction of the state store (docs/developer-guide.md, section 14).
//
// The store has one connection. A transaction that starts git, asks the network or opens a second transaction holds
// up every other user of the store, or waits for itself for ever. Check follows the calls out of each function that
// runs in a transaction, and reports each path that reaches such work.
//
// A function runs in a transaction when it takes the transaction as a parameter, or when such a function calls it. A
// call through a variable, a parameter or a field goes to each function that the module puts in it. A call through an
// interface of the module goes to each type of the module that implements it. Check does not see a function that comes
// out of a map, a slice or a call.
package txcheck

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
)

// Config holds the rules. ci/txcheck.json holds the values.
type Config struct {
	// Tx is the full name of the transaction's type, such as example.com/m/state.Tx.
	Tx string `json:"tx"`
	// Forbidden are the functions that no transaction may reach.
	Forbidden []Rule `json:"forbidden"`
}

// Rule names functions by the start of their full name, such as os/exec. or (*net/http.Client).
type Rule struct {
	Func   string `json:"func"`
	Reason string `json:"reason"`
}

// Package is one package with its syntax and types. All packages of one Check must share one set of types.
type Package struct {
	Files []*ast.File
	Info  *types.Info
	Types *types.Package
}

// Finding is one path from a function in a transaction to forbidden work.
type Finding struct {
	Pos token.Position
	// Path holds the names of the functions, from the one in the transaction to the forbidden one.
	Path   []string
	Reason string
}

func (f Finding) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", f.Pos.Filename, f.Pos.Line, strings.Join(f.Path, " -> "), f.Reason)
}

// fn is a function of the module: a declaration or a literal.
type fn struct {
	name   string
	pos    token.Position
	params []*types.Var
	calls  []call
	// inTx is true when the function takes the transaction.
	inTx bool
}

// value is what an expression of a function type names: a function by its full name, one of the module, or a variable,
// such as a parameter or a field. The others are zero.
type value struct {
	name string
	fn   *fn
	v    *types.Var
}

// call is one call in a function. Each of to may run.
type call struct {
	to   []value
	args map[int]value
}

type checker struct {
	cfg   Config
	fset  *token.FileSet
	funcs map[string]*fn
	all   []*fn
	// held are the functions that each variable may hold. flows are the copies from one variable to another.
	held  map[*types.Var]map[value]bool
	flows map[*types.Var]map[*types.Var]bool
	// named are the types of the module that can implement an interface, and ours its packages.
	named []types.Type
	ours  map[*types.Package]bool
}

// Check gives the findings of the packages, by place. It fails when no function takes the transaction, as the
// config then names a type that is gone.
func Check(fset *token.FileSet, pkgs []Package, cfg Config) ([]Finding, error) {
	c := &checker{
		cfg: cfg, fset: fset, funcs: map[string]*fn{}, ours: map[*types.Package]bool{},
		held: map[*types.Var]map[value]bool{}, flows: map[*types.Var]map[*types.Var]bool{},
	}
	for _, p := range pkgs {
		c.addNamed(p.Types)
	}
	// Every declaration has its entry before the first body is read, so that a call can name any of them.
	var bodies []func()
	for _, p := range pkgs {
		for _, file := range p.Files {
			for _, d := range file.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok {
					// A variable of the package can hold a function.
					bodies = append(bodies, func() { c.read(p, &fn{name: p.Types.Path()}, d) })
					continue
				}
				obj, ok := p.Info.Defs[fd.Name].(*types.Func)
				if !ok || fd.Body == nil {
					continue
				}
				f := c.add(obj.FullName(), fd.Pos(), obj.Signature())
				c.funcs[f.name] = f
				bodies = append(bodies, func() { c.read(p, f, fd.Body) })
			}
		}
	}
	for _, read := range bodies {
		read()
	}
	if !slices.ContainsFunc(c.all, func(f *fn) bool { return f.inTx }) {
		return nil, fmt.Errorf("no function takes a %s: is the name in the config right?", cfg.Tx)
	}
	c.spread()
	return c.findings(), nil
}

func (c *checker) addNamed(p *types.Package) {
	c.ours[p] = true
	for _, name := range p.Scope().Names() {
		tn, ok := p.Scope().Lookup(name).(*types.TypeName)
		if !ok || types.IsInterface(tn.Type()) {
			continue
		}
		if n, ok := tn.Type().(*types.Named); ok && n.TypeParams().Len() > 0 {
			continue // A generic type implements an interface only once it has its type arguments.
		}
		c.named = append(c.named, types.NewPointer(tn.Type()))
	}
}

func (c *checker) add(name string, pos token.Pos, sig *types.Signature) *fn {
	f := &fn{name: name, pos: c.fset.Position(pos)}
	for v := range sig.Params().Variables() {
		f.params = append(f.params, v)
		if p, ok := v.Type().(*types.Pointer); ok && types.TypeString(p.Elem(), nil) == c.cfg.Tx {
			f.inTx = true
		}
	}
	c.all = append(c.all, f)
	return f
}

// reader reads one body.
type reader struct {
	*checker
	p    Package
	f    *fn
	lits map[*ast.FuncLit]*fn
}

// read collects the calls of a body, and which functions its variables get.
func (c *checker) read(p Package, f *fn, body ast.Node) {
	r := &reader{checker: c, p: p, f: f, lits: map[*ast.FuncLit]*fn{}}
	ast.Inspect(body, r.visit)
}

func (r *reader) visit(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.GoStmt:
		// Another goroutine does not hold up the transaction. Its arguments are read here.
		for _, a := range n.Call.Args {
			ast.Inspect(a, r.visit)
		}
		return false
	case *ast.FuncLit:
		// A literal that no variable gets, such as a deferred one, runs in the function around it.
		if _, known := r.lits[n]; !known {
			r.f.calls = append(r.f.calls, call{to: []value{{fn: r.lit(n)}}})
		}
		return false
	case *ast.AssignStmt:
		if len(n.Lhs) == len(n.Rhs) {
			for i, l := range n.Lhs {
				r.give(r.target(l).v, n.Rhs[i])
			}
		}
	case *ast.ValueSpec:
		if len(n.Names) == len(n.Values) {
			for i, l := range n.Names {
				r.give(r.target(l).v, n.Values[i])
			}
		}
	case *ast.KeyValueExpr:
		if id, ok := n.Key.(*ast.Ident); ok {
			r.give(r.target(id).v, n.Value)
		}
	case *ast.CallExpr:
		r.call(n)
	}
	return true
}

// lit gives the entry of a function literal.
func (r *reader) lit(l *ast.FuncLit) *fn {
	if r.lits[l] == nil {
		sig, _ := r.p.Info.TypeOf(l).(*types.Signature)
		f := r.add("a function in "+r.f.name, l.Pos(), sig)
		r.lits[l] = f
		r.read(r.p, f, l.Body)
	}
	return r.lits[l]
}

// give notes that the variable v gets the value of an expression.
func (r *reader) give(v *types.Var, e ast.Expr) {
	if v != nil {
		r.flow(v, r.target(e))
	}
}

func (r *reader) call(n *ast.CallExpr) {
	to := r.target(n.Fun)
	cl := call{to: []value{to}, args: map[int]value{}}
	if sel, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr); ok {
		cl.to = append(cl.to, r.implementations(r.p.Info.Selections[sel])...)
	}
	for i, a := range n.Args {
		v := r.target(a)
		switch {
		case v == value{}:
		case to.v == nil && r.funcs[to.name] == nil && to.fn == nil && len(cl.to) == 1:
			// Code outside the module, such as slices.SortFunc, calls the function that it gets.
			r.f.calls = append(r.f.calls, call{to: []value{v}})
		default:
			cl.args[i] = v
		}
	}
	r.f.calls = append(r.f.calls, cl)
}

// target gives the function or the variable that an expression names.
func (r *reader) target(e ast.Expr) value {
	var id *ast.Ident
	switch x := ast.Unparen(e).(type) {
	case *ast.FuncLit:
		return value{fn: r.lit(x)}
	case *ast.IndexExpr: // A generic function with its type argument.
		return r.target(x.X)
	case *ast.IndexListExpr:
		return r.target(x.X)
	case *ast.SelectorExpr:
		id = x.Sel
	case *ast.Ident:
		id = x
	default:
		return value{}
	}
	switch o := r.p.Info.ObjectOf(id).(type) {
	case *types.Func:
		return value{name: o.Origin().FullName()}
	case *types.Var:
		if _, ok := o.Type().Underlying().(*types.Signature); ok {
			return value{v: o.Origin()}
		}
	}
	return value{}
}

// implementations gives the methods of the module that a call through an interface may reach.
func (c *checker) implementations(sel *types.Selection) []value {
	if sel == nil || sel.Kind() != types.MethodVal || !c.ours[sel.Obj().Pkg()] {
		return nil
	}
	iface, ok := sel.Recv().Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	var out []value
	for _, t := range c.named {
		if !types.Implements(t, iface) {
			continue
		}
		m, _, _ := types.LookupFieldOrMethod(t, true, sel.Obj().Pkg(), sel.Obj().Name())
		if f, ok := m.(*types.Func); ok {
			out = append(out, value{name: f.Origin().FullName()})
		}
	}
	return out
}

// flow notes that the variable to may hold from. It reports whether that is new.
func (c *checker) flow(to *types.Var, from value) bool {
	if from.v != nil {
		if c.flows[to] == nil {
			c.flows[to] = map[*types.Var]bool{}
		}
		known := c.flows[to][from.v]
		c.flows[to][from.v] = true
		return !known
	}
	if c.held[to] == nil {
		c.held[to] = map[value]bool{}
	}
	known := from == value{} || c.held[to][from]
	if !known {
		c.held[to][from] = true
	}
	return !known
}

// spread passes the functions on from variable to variable, and from each call to the parameters of what it calls,
// until nothing is new.
func (c *checker) spread() {
	for changed := true; changed; {
		changed = c.copyHeld()
		for _, f := range c.all {
			for _, cl := range f.calls {
				for _, callee := range c.callees(cl) {
					changed = c.pass(callee.fn, cl.args) || changed
				}
			}
		}
	}
}

// copyHeld gives each variable the functions of the variables that it is a copy of.
func (c *checker) copyHeld() bool {
	changed := false
	for to, from := range c.flows {
		for v := range from {
			for f := range c.held[v] {
				changed = c.flow(to, f) || changed
			}
		}
	}
	return changed
}

// pass gives the arguments of a call to the parameters of f, or of nothing when f is nil.
func (c *checker) pass(f *fn, args map[int]value) bool {
	changed := false
	for i, a := range args {
		if f != nil && i < len(f.params) {
			changed = c.flow(f.params[i], a) || changed
		}
	}
	return changed
}

// callees gives the functions that a call may run. fn is nil for one outside the module.
func (c *checker) callees(cl call) []value {
	var out []value
	for _, to := range cl.to {
		if to.v == nil {
			out = append(out, c.known(to))
			continue
		}
		for f := range c.held[to.v] {
			out = append(out, c.known(f))
		}
	}
	return out
}

// known fills in the name and the entry of a function.
func (c *checker) known(v value) value {
	if v.fn == nil {
		v.fn = c.funcs[v.name]
	} else {
		v.name = v.fn.name
	}
	return v
}

// findings gives the shortest path from the functions in a transaction to each forbidden function.
func (c *checker) findings() []Finding {
	found := map[string]Finding{}
	for _, f := range c.all {
		if !f.inTx {
			continue
		}
		for _, x := range c.reach(f) {
			// Many functions in a transaction can share the end of a path. The shortest path says it best.
			key := strings.Join(x.Path[max(0, len(x.Path)-2):], " ")
			if old, ok := found[key]; !ok || len(x.Path) < len(old.Path) {
				found[key] = x
			}
		}
	}
	return slices.SortedFunc(maps.Values(found), func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.Pos.Filename, b.Pos.Filename), cmp.Compare(a.Pos.Line, b.Pos.Line), slices.Compare(a.Path, b.Path))
	})
}

// reach gives the shortest path from a function to each forbidden function that it may run.
func (c *checker) reach(from *fn) []Finding {
	type step struct {
		f    *fn
		path []string
	}
	var out []Finding
	seen := map[*fn]bool{from: true}
	for queue := []step{{from, []string{from.name}}}; len(queue) > 0; queue = queue[1:] {
		at := queue[0]
		for _, cl := range at.f.calls {
			for _, to := range c.callees(cl) {
				path := append(slices.Clone(at.path), to.name)
				if i := slices.IndexFunc(c.cfg.Forbidden, func(r Rule) bool { return strings.HasPrefix(to.name, r.Func) }); i >= 0 {
					out = append(out, Finding{Pos: from.pos, Path: path, Reason: c.cfg.Forbidden[i].Reason})
				} else if to.fn != nil && !seen[to.fn] {
					seen[to.fn] = true
					queue = append(queue, step{to.fn, path})
				}
			}
		}
	}
	return out
}
