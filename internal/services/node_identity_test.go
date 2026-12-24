package services

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/dsyorkd/pi-controller/internal/models"
)

func TestWithoutIdentityDropsTheFieldsAnOperatorMayNotWrite(t *testing.T) {
	ip, name, model, nodeName := "192.0.2.1", "pi", "Pi 5", "k8s"
	cluster := uint(1)
	status, role := models.NodeStatusReady, models.NodeRoleWorker
	req := UpdateNodeRequest{Name: &name, IPAddress: &ip, MACAddress: &ip, Status: &status, Role: &role, ClusterID: &cluster, NodeName: &nodeName, Model: &model}

	loose := req.WithoutIdentity(&models.Node{})
	assert.Nil(t, loose.IPAddress)
	assert.Nil(t, loose.MACAddress)
	assert.Nil(t, loose.Status)
	assert.Nil(t, loose.Role)
	assert.Nil(t, loose.ClusterID)
	assert.Nil(t, loose.NodeName)
	assert.Equal(t, &name, loose.Name, "an unclustered node may be renamed")
	assert.Equal(t, &model, loose.Model)

	clustered := req.WithoutIdentity(&models.Node{ClusterID: &cluster})
	assert.Nil(t, clustered.Name, "a clustered node's name is part of its identity")
	assert.Equal(t, &model, clustered.Model)
}
