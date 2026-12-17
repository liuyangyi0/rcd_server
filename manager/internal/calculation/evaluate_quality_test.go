package calculation

import (
	"fmt"
	"testing"

	"rcd_manager/internal/domain"
)

func TestRunnerPropagatesUncertainAboveInformativeGood(t *testing.T) {
	const uncertain domain.StatusCode = 0x40900080
	goodStatuses := []struct {
		name   string
		status domain.StatusCode
	}{
		{"information_bits", 0x00000080},
		{"good_subcode", 0x00300000},
		{"good_subcode_and_information", 0x00300480},
	}
	for _, good := range goodStatuses {
		t.Run(good.name, func(t *testing.T) {
			cases := []struct {
				name, expression string
				value            float64
				status           domain.StatusCode
			}{
				{"binary_good_left", "A + B", 3, good.status},
				{"binary_good_right", "B + A", 3, good.status},
				{"binary_uncertain_right", "A + U", 4, uncertain},
				{"binary_uncertain_left", "U + A", 4, uncertain},
				{"if_uncertain_selected_branch", "IF(A, U, B)", 3, uncertain},
				{"if_uncertain_condition", "IF(U, A, B)", 1, uncertain},
				{"if_good_condition", "IF(A, B, U)", 2, good.status},
				{"if_good_selected_branch", "IF(1, A, U)", 1, good.status},
				{"if_good_selected_else_branch", "IF(0, U, A)", 1, good.status},
				{"if_unexecuted_uncertain_branch", "IF(0, U, B)", 2, domain.StatusGood},
				{"and_unexecuted_uncertain_operand", "0 && U", 0, domain.StatusGood},
				{"or_unexecuted_uncertain_operand", "1 || U", 1, domain.StatusGood},
			}
			for _, test := range cases {
				t.Run(test.name, func(t *testing.T) {
					config := testConfig(t, fmt.Sprintf(`[[rules]]
kks_calc="OUT"
data_type="double"
expression=%q
[[rules]]
kks_calc="FOLLOW"
data_type="double"
expression="OUT + 1"
`, test.expression))
					plan, err := Compile(config, scalarInputs("A", "B", "U"))
					if err != nil {
						t.Fatal(err)
					}
					results := NewRunner(plan).Reset(map[string]Input{
						"A": {Type: domain.DataTypeDouble, Value: float64(1), StatusCode: good.status},
						"B": {Type: domain.DataTypeDouble, Value: float64(2), StatusCode: domain.StatusGood},
						"U": {Type: domain.DataTypeDouble, Value: float64(3), StatusCode: uncertain},
					}, 1, 1)
					if len(results) != 2 {
						t.Fatalf("expected OUT and FOLLOW, got %+v", results)
					}
					for i, result := range results {
						if result.StatusCode != test.status || result.Value != test.value+float64(i) {
							t.Fatalf("%s: value=%v status=0x%08X; want value=%v status=0x%08X", result.NodeID, result.Value, result.StatusCode, test.value+float64(i), test.status)
						}
					}
				})
			}
		})
	}
}

func TestWorseStatusRetainsSpecificBadPriority(t *testing.T) {
	// These are the existing calculation priorities, including statuses whose
	// information bits must not change their base-code priority.
	statuses := []domain.StatusCode{
		0x00300480,
		0x40900080,
		domain.StatusBadWaitingInitialData | 0x80,
		domain.StatusBadNoCommunication | 0x80,
		domain.StatusBadUnexpectedError | 0x80,
		domain.StatusBadConfigurationError | 0x80,
		domain.StatusBadOutOfService | 0x80,
	}
	for i, lower := range statuses {
		for _, higher := range statuses[i+1:] {
			for _, operands := range [][2]domain.StatusCode{{lower, higher}, {higher, lower}} {
				if got := worseStatus(operands[0], operands[1]); got != higher {
					t.Errorf("worseStatus(0x%08X, 0x%08X)=0x%08X; want 0x%08X", operands[0], operands[1], got, higher)
				}
			}
		}
	}
	// Equal-severity informative codes keep the existing left-first rule.
	if got := worseStatus(0x00300000, 0x00000080); got != 0x00300000 {
		t.Fatalf("distinct Good codes were combined or replaced: 0x%08X", got)
	}
}
