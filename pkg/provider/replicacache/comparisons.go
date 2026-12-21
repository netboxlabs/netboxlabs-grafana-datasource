package replicacache

import (
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

const (
	opGTE = "gte"
	opLTE = "lte"
)

// The replica compares with gt and lt only. On a column whose values are all
// multiples of one step — 1 for whole numbers, 0.01 for a DECIMAL(8,2) — the
// inclusive comparisons have exact strict equivalents, because there is no
// stored value strictly between a multiple of the step and the next one:
//
//	>= x  is  > ceil(x) - step        <= x  is  < floor(x) + step
//	>  x  is  > floor(x)              <  x  is  < ceil(x)
//
// with floor and ceil taken to the step. The last two change no answer; they
// put the literal on the column's own scale, so the result never depends on
// how the service rounds a finer one. Floating-point columns have no step, and
// a neighbour computed in float64 does not survive a FLOAT column's own
// conversion, so they get no inclusive comparison; NetBox stores none.

// plainDecimal is the number syntax accepted: digits with an optional point and
// sign. big.Rat would also take "1/2", "0x10" and exponents, none of which a
// filter value means.
var plainDecimal = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d*)?|\.\d+)$`)

var decimalType = regexp.MustCompile(`^DECIMAL\((\d+),\s*(\d+)\)$`)

// isDecimalType reports whether the datasource reads a column as DECIMAL(p,s):
// typed so by the catalogue, or a text column the schema marks DECIMAL
// (schemaColumn.columnType).
func isDecimalType(t string) bool {
	return decimalType.MatchString(strings.ToUpper(strings.TrimSpace(t)))
}

// wholeNumberBits is the width of each whole-number type the catalogue names.
// Each is two's complement, -2^(n-1) to 2^(n-1) - 1, HUGEINT included: the
// replica's DuckDB (v1.5.5) holds -2^127.
var wholeNumberBits = map[string]uint{"TINYINT": 8, "SMALLINT": 16, "INTEGER": 32, "BIGINT": 64, "HUGEINT": 128}

// stepOf returns the step a column's values are multiples of, as a decimal
// scale (0 for whole numbers), and the range the type holds. ok is false for
// every type without one.
func stepOf(duckType string) (scale int, lo, hi *big.Rat, ok bool) {
	t := strings.ToUpper(strings.TrimSpace(duckType))
	if bits, whole := wholeNumberBits[t]; whole {
		limit := new(big.Int).Lsh(big.NewInt(1), bits-1)
		hiInt := new(big.Int).Sub(limit, big.NewInt(1))
		loInt := new(big.Int).Neg(limit)
		return 0, new(big.Rat).SetInt(loInt), new(big.Rat).SetInt(hiInt), true
	}
	m := decimalType.FindStringSubmatch(t)
	if m == nil {
		return 0, nil, nil, false
	}
	precision, _ := strconv.Atoi(m[1])
	scale, _ = strconv.Atoi(m[2])
	if precision < 1 || precision > 38 || scale > precision {
		return 0, nil, nil, false
	}
	// The largest DECIMAL(p,s) is 10^(p-s) less one step.
	hi = new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(precision-scale)), nil))
	hi.Sub(hi, stepRat(scale))
	return scale, new(big.Rat).Neg(hi), hi, true
}

func stepRat(scale int) *big.Rat {
	return new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil))
}

// floorTo is x rounded down to a multiple of 10^-scale. big.Int's Div rounds
// toward negative infinity for a positive divisor, which a Rat's denominator
// always is.
func floorTo(x *big.Rat, scale int) *big.Rat {
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
	scaled := new(big.Int).Mul(x.Num(), unit)
	q := new(big.Int).Div(scaled, x.Denom())
	return new(big.Rat).SetFrac(q, unit)
}

func ceilTo(x *big.Rat, scale int) *big.Rat {
	return new(big.Rat).Neg(floorTo(new(big.Rat).Neg(x), scale))
}

// rewriteComparisons turns >= and <= into the strict comparisons the replica
// has, and puts > and < on the column's scale, for every whole-number and
// DECIMAL column; on a DECIMAL column it puts the values of = and its negation
// on the scale too (decimalOperands). Anything else passes through for
// validateFilters and buildFilterValues to judge as before. The entity must be
// ingested: the rewrite needs the column's type.
//
// Past the edge of the type the comparison would send a literal the type
// cannot hold, which the replica refuses, but the filter is still exact: > or
// >= past the largest value is no row (none), and < or <= past it every row
// with a value (is-not-empty, or nothing on a NOT NULL column); the reverse
// past the smallest.
func rewriteComparisons(filters []provider.Filter, e entity, c *catalog) (out []provider.Filter, none bool, err error) {
	out = make([]provider.Filter, 0, len(filters))
	seen := map[string]bool{}
	notEmpty := map[string]bool{}
	emptied := map[string]bool{} // an equality none of whose values a column holds
	for _, f := range filters {
		op := f.Operator
		strict, inclusive := map[string]string{opGTE: opGT, opLTE: opLT}[op]
		if op == opGT || op == opLT {
			strict = op
		}
		values := splitValues(f.Value)
		col, known := filterColumn(e, c, f.Field)
		if (op == opExact || op == "n") && known && len(values) > 0 && isDecimalType(col.Type) {
			kept, plain := decimalOperands(values, col.Type)
			switch {
			case !plain:
				out = append(out, f) // validateFilters refuses it, as written
			case len(kept) > 0:
				f.Value = strings.Join(kept, ",")
				out = append(out, f)
			case op == opExact:
				// Equal to none of them, but NetBox ORs the rows of one field
				// (weight=10.001&weight=10), so it is no row only when no other
				// equality on the field is left (below).
				emptied[f.Field] = true
			}
			// A negation of values no row holds excludes nothing, and is dropped.
			continue
		}
		scale, lo, hi, stepped := stepOf(col.Type)
		if strict == "" || len(values) == 0 || !known || !stepped || !slices.Contains(col.Operators, strict) {
			out = append(out, f)
			continue
		}
		refuse := func(reason string) error {
			return &UnsupportedFilterError{Field: fieldLabel(f), Operator: f.Operator, Reason: reason}
		}
		// buildFilterValues makes both checks too, but after this rewrite it
		// would name gt where the panel said gte.
		if len(values) > 1 {
			return nil, false, refuse("a comparison accepts a single value, but several were given")
		}
		if seen[f.Field+"|"+strict] {
			return nil, false, refuse("the same comparison is applied twice to this field; this backend cannot combine them, so remove one")
		}
		seen[f.Field+"|"+strict] = true

		x, isNumber := parseNumber(values[0])
		if !isNumber {
			// A DECIMAL column is held to a plain decimal for > and < too: a
			// marked one's replica refuses any other operand with a bare 400.
			if inclusive || isDecimalType(col.Type) {
				return nil, false, refuse(fmt.Sprintf("a %s column takes a number to compare with, and %q is not one", strings.ToLower(col.Type), values[0]))
			}
			out = append(out, f) // as before: sent as given
			continue
		}
		var bound *big.Rat
		switch op {
		case opGTE:
			bound = new(big.Rat).Sub(ceilTo(x, scale), stepRat(scale))
		case opLTE:
			bound = new(big.Rat).Add(floorTo(x, scale), stepRat(scale))
		case opGT:
			bound = floorTo(x, scale)
		case opLT:
			bound = ceilTo(x, scale)
		}
		if bound.Cmp(lo) < 0 || bound.Cmp(hi) > 0 {
			// Past the high end, > and >= hold for no value and < and <= for
			// every one; past the low end, the reverse.
			if (bound.Cmp(hi) > 0) == (strict == opGT) {
				// No row; the rest is still validated by the caller.
				none = true
				continue
			}
			if !col.Nullable {
				continue // every row has a value
			}
			if !slices.Contains(col.Operators, "isnull") {
				return nil, false, refuse(fmt.Sprintf("every value a %s column holds satisfies this, so it means \"has any value\", which this column cannot be filtered on", strings.ToLower(col.Type)))
			}
			notEmpty[f.Field] = true
			out = append(out, provider.Filter{Field: f.Field, Operator: opNEmpty, Label: f.Label})
			continue
		}
		out = append(out, provider.Filter{Field: f.Field, Operator: strict, Value: bound.FloatString(scale), Label: f.Label})
	}
	// "Has a value" beside the panel's own "is empty" on that field — on a
	// NetBox number, its IS NULL (translateFilters) — is no row.
	for _, f := range out {
		if (f.Operator == opEmpty || f.Operator == opIsNull) && notEmpty[f.Field] {
			none = true
		}
	}
	for field := range emptied {
		if !slices.ContainsFunc(out, func(f provider.Filter) bool { return f.Field == field && equalityOperator(f.Operator) }) {
			none = true // the rest is still validated by the caller
		}
	}
	return out, none, nil
}

// decimalOperands puts the values of an equality on a DECIMAL column on the
// column's scale, as the replica takes them (10.5 is 10.50 on a DECIMAL(8,2),
// .5 is 0.50), once each. A value the column cannot hold, finer than its scale
// (9.001) or past its precision, equals no stored value, as NetBox compares it,
// and is dropped. plain is false when a value is not a plain decimal, which
// validateFilters refuses as written.
func decimalOperands(values []string, colType string) (kept []string, plain bool) {
	scale, lo, hi, stepped := stepOf(colType)
	if !stepped {
		return values, true
	}
	for _, v := range values {
		x, ok := parseNumber(v)
		if !ok {
			return nil, false
		}
		if x.Cmp(floorTo(x, scale)) != 0 || x.Cmp(lo) < 0 || x.Cmp(hi) > 0 {
			continue
		}
		if s := x.FloatString(scale); !slices.Contains(kept, s) {
			kept = append(kept, s)
		}
	}
	return kept, true
}

// parseNumber reads a plain decimal exactly.
func parseNumber(s string) (*big.Rat, bool) {
	if !plainDecimal.MatchString(s) {
		return nil, false
	}
	return new(big.Rat).SetString(s)
}

// filterColumn is the column a filter on field compares: the stored column, or
// for an expanded name the target's column.
func filterColumn(e entity, c *catalog, field string) (column, bool) {
	if own, ok := e.column(field); ok {
		return own, true
	}
	if via, target, ok := e.expandedColumn(field); ok && via.Ref.Available {
		return targetColumn(c, via.Ref, target), true
	}
	return column{}, false
}
