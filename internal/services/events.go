package services

// EventPublisher receives change events from the services so they can be
// pushed to live clients. A nil publisher is valid and drops events.
type EventPublisher interface {
	Publish(topic, event string, payload interface{})
}

// Event topics and names published by the services.
const (
	TopicNodes    = "nodes"
	TopicClusters = "clusters"
	TopicGPIO     = "gpio"

	EventNodeCreated    = "node.created"
	EventNodeUpdated    = "node.updated"
	EventNodeDeleted    = "node.deleted"
	EventClusterCreated = "cluster.created"
	EventClusterUpdated = "cluster.updated"
	EventClusterDeleted = "cluster.deleted"
	EventGPIOCreated    = "gpio.created"
	EventGPIOUpdated    = "gpio.updated"
	EventGPIODeleted    = "gpio.deleted"
	EventGPIOValue      = "gpio.value"
)

// events holds an optional publisher; embedded by each service.
type events struct{ pub EventPublisher }

// SetPublisher makes the service publish change events to p.
func (e *events) SetPublisher(p EventPublisher) { e.pub = p }

func (e *events) publish(topic, event string, payload interface{}) {
	if e.pub != nil {
		e.pub.Publish(topic, event, payload)
	}
}

// deletedPayload is the payload of every *.deleted event.
type deletedPayload struct {
	ID uint `json:"id"`
}

// GPIOValueEvent is the payload of gpio.value, sent after a read or write.
type GPIOValueEvent struct {
	DeviceID  uint `json:"device_id"`
	NodeID    uint `json:"node_id"`
	PinNumber int  `json:"pin_number"`
	Value     int  `json:"value"`
}
