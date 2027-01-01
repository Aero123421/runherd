package vm

import "math"

const (
	// HyperVDefaultWeight is Hyper-V's default relative CPU weight.
	HyperVDefaultWeight = 100
	// HyperVMinReserveWeight bounds weights derived from cpu_reserve above
	// the yield weight (1).
	HyperVMinReserveWeight = 10
	// HyperVMaxWeight is Hyper-V's maximum relative CPU weight.
	HyperVMaxWeight = 10000
	// MaxReserveNice caps Unix nice adjustments derived from cpu_reserve so
	// VMs never boost above normal host processes and stay within 0..19.
	MaxReserveNice = 19
)

// HyperVWeight returns the baseline Hyper-V RelativeWeight for a VM with the
// given cpu_reserve in millicores (1000 = 1 core). A zero or negative value
// returns 0, meaning no cpu_reserve override was configured (legacy default).
func HyperVWeight(reserveMilli int) int {
	if reserveMilli <= 0 {
		return 0
	}
	if reserveMilli >= HyperVMaxWeight*10 {
		return HyperVMaxWeight
	}
	w := (reserveMilli + 5) / 10 // round to nearest: 1000 milli -> weight 100
	return min(max(w, HyperVMinReserveWeight), HyperVMaxWeight)
}

// ReserveNice returns a non-negative Unix nice value (0..19) approximating the
// per-vCPU CPU share implied by cpu_reserve/cpu on schedulers where each step
// reduces weight by roughly 1.25x (Linux CFS/EEVDF, Darwin).
//
// A zero or negative reserveMilli (legacy), non-positive cpu, or reserveMilli
// >= cpu*1000 returns 0 (no adjustment).
func ReserveNice(cpu, reserveMilli int) int {
	if cpu <= 0 || reserveMilli <= 0 {
		return 0
	}
	full := int64(cpu) * 1000
	if int64(reserveMilli) >= full {
		return 0
	}
	n := int(math.Round(math.Log(float64(full)/float64(reserveMilli)) / math.Log(1.25)))
	return min(max(n, 0), MaxReserveNice)
}
