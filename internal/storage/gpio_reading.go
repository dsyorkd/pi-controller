package storage

import (
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// RecordGPIOReading stores a reading for a device. With onlyIfChanged, nothing
// is stored when the newest reading of the device already has this value, so
// that polling a pin (over REST or gRPC) does not grow the table. It reports
// whether a row was added.
func (d *Database) RecordGPIOReading(deviceID uint, value float64, onlyIfChanged bool) (bool, error) {
	if onlyIfChanged {
		var last models.GPIOReading
		err := d.db.Where("device_id = ?", deviceID).Order("timestamp DESC, id DESC").Limit(1).Find(&last).Error
		if err == nil && last.ID != 0 && last.Value == value {
			return false, nil
		}
	}
	reading := models.GPIOReading{DeviceID: deviceID, Value: value, Timestamp: time.Now()}
	if err := d.db.Create(&reading).Error; err != nil {
		return false, err
	}
	return true, nil
}
