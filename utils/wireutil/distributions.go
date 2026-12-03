package wireutil

import (
	"fmt"
	"math"
	"sync"
)

// The tables of netem's jitter distributions are iproute2's, made as its netem/normal.c, pareto.c and
// paretonormal.c make the .dist files tc reads (NIST-PD, from NIST Net), entry for entry: each holds 4096
// points of a scaled inverse of the distribution's CDF, a standard deviation being netemDistScale.
const (
	netemDistScale = 8192
	distCDFSize    = 16384
	paretoShape    = 3.0
)

var distributions = map[string]func() []int16{
	"normal":       sync.OnceValue(normalTable),
	"pareto":       sync.OnceValue(paretoTable),
	"paretonormal": sync.OnceValue(paretoNormalTable),
}

// distributionTable returns the table of the distribution name.
func distributionTable(name string) ([]int16, error) {
	t, ok := distributions[name]
	if !ok {
		return nil, fmt.Errorf("distribution %q: normal, pareto or paretonormal", name)
	}
	return t(), nil
}

func clampInt16(v int) int16 {
	return int16(max(min(v, math.MaxInt16), math.MinInt16))
}

// normalQuantiles is the x of each step of the standard normal CDF, read off a fine sweep of x.
func normalQuantiles() []float64 {
	table := make([]float64, distCDFSize+1)
	for x := -10.0; x < 10.05; x += .00005 {
		i := int(math.RoundToEven(distCDFSize * (.5 + .5*math.Erf(x/math.Sqrt(2.0)))))
		table[i] = x
	}
	return table
}

func normalTable() []int16 {
	q := normalQuantiles()
	out := make([]int16, 0, distCDFSize/4)
	for i := 0; i < distCDFSize; i += 4 {
		out = append(out, clampInt16(int(math.RoundToEven(q[i]*netemDistScale))))
	}
	return out
}

// paretoValue is the pareto table's entry for the step i of 65536, shifted and scaled to netem's units.
func paretoValue(i int) int {
	d := 1.0 / math.Pow(float64(i)/65536, 1.0/paretoShape)
	d = (d - 1.5) * ((4.0 / 3.0) * netemDistScale)
	return int(math.RoundToEven(min(d, math.MaxInt16)))
}

func paretoTable() []int16 {
	out := make([]int16, 0, distCDFSize/4)
	for i := 65536; i > 0; i -= 16 {
		out = append(out, int16(paretoValue(i)))
	}
	return out
}

// paretoNormalTable is a quarter normal and three quarters pareto.
func paretoNormalTable() []int16 {
	q := normalQuantiles()
	out := make([]int16, 0, distCDFSize/4)
	for i := 0; i < distCDFSize; i += 4 {
		n := int(math.RoundToEven(q[i] * netemDistScale))
		out = append(out, clampInt16((n+3*paretoValue(65536-4*i))/4))
	}
	return out
}
