package models

// Setting is one controller-wide setting, such as the address of the Netdata
// server that Observe reads metrics from.
type Setting struct {
	Key   string `json:"key" gorm:"primaryKey"`
	Value string `json:"value"`
}
