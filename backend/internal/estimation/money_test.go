package estimation

import (
	"math/big"
	"testing"
)

func TestMoneyRounding(t *testing.T) {
	for _, tt := range []struct{ input, round, truncate string }{
		{"1.005", "1.01", "1.00"},
		{"-1.005", "-1.01", "-1.00"},
		{"0.004", "0.00", "0.00"},
		{"0.009", "0.01", "0.00"},
		{"68.33333333", "68.33", "68.33"},
	} {
		t.Run(tt.input, func(t *testing.T) {
			value, _ := new(big.Rat).SetString(tt.input)
			if round, truncate := RoundMoney(value).FloatString(2), TruncateMoney(value).FloatString(2); round != tt.round || truncate != tt.truncate {
				t.Fatalf("round=%s truncate=%s, want %s and %s", round, truncate, tt.round, tt.truncate)
			}
		})
	}
}
