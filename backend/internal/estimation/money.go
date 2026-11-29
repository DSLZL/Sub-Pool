package estimation

import (
	"math/big"
	"strings"
)

const MoneyScale = 2

func RoundMoney(value *big.Rat) *big.Rat {
	rounded, _ := new(big.Rat).SetString(value.FloatString(MoneyScale))
	return rounded
}

func TruncateMoney(value *big.Rat) *big.Rat {
	scaled := new(big.Int).Mul(value.Num(), big.NewInt(100))
	return new(big.Rat).SetFrac(scaled.Quo(scaled, value.Denom()), big.NewInt(100))
}

func (a *Amount) RoundMoney() *Amount {
	value, ok := a.Rational()
	if !ok {
		return a
	}
	return Exact(RoundMoney(value))
}

// HasCentPrecision checks the scale of an already validated decimal.
func HasCentPrecision(value string) bool {
	_, decimals, _ := strings.Cut(value, ".")
	return len(decimals) <= MoneyScale
}
