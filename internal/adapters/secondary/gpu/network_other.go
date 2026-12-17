//go:build !linux

package gpu

func getNetworkBandwidth() (float64, float64, float64, float64) {
	return 0, 0, 1000.0, 0
}
