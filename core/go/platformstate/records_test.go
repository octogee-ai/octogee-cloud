package platformstate

import "testing"

func TestExplicitNullFence(t *testing.T) {
	t.Parallel()
	for _, column := range []ColumnSpec{col("redeemedAt", ColBigint), col("actionClaimId", ColText), col("allocationGeneration", ColInteger)} {
		checks := EqualsFence("absent", column, nil)
		if len(checks) != 1 {
			t.Fatalf("explicit absence check for %s was omitted", column.Field)
		}
		params := &SQLParams{}
		condition, err := fencePredicate(checks[0], params)
		if err != nil || condition != column.Column+" IS NULL" || len(params.Values) > 0 || !fenceHolds(checks[0], nil) || fenceHolds(checks[0], 1) {
			t.Errorf("invalid %s fence %q, err %v", column.Field, condition, err)
		}
	}
}
