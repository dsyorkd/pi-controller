package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// fakeAppAgent stands in for a node's agent and reports whatever it was last told.
type fakeAppAgent struct {
	mu       sync.Mutex
	deploys  []*pb.DeployAppRequest
	removes  []*pb.RemoveAppRequest
	deployed bool
}

func (a *fakeAppAgent) DeployApp(_ context.Context, _ *models.Node, req *pb.DeployAppRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if req.App != "pihole" && req.App != "mariadb" && req.App != "wordpress" && req.App != "gitea" && req.App != "fileserver" {
		return status.Error(codes.InvalidArgument, `unknown app "`+req.App+`"`)
	}
	if a.deployed {
		return status.Error(codes.FailedPrecondition, "pihole is already deployed; remove it first")
	}
	a.deploys = append(a.deploys, req)
	a.deployed = true
	return nil
}

func (a *fakeAppAgent) RemoveApp(_ context.Context, _ *models.Node, req *pb.RemoveAppRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.removes = append(a.removes, req)
	a.deployed = false
	return nil
}

func (a *fakeAppAgent) AppStatus(_ context.Context, _ *models.Node, _ string) (*pb.GetAppStatusResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.deployed {
		return &pb.GetAppStatusResponse{Phase: pb.AppPhase_APP_PHASE_NOT_DEPLOYED, Image: "pihole/pihole:latest"}, nil
	}
	return &pb.GetAppStatusResponse{
		Phase: pb.AppPhase_APP_PHASE_RUNNING, Image: "pihole/pihole:latest",
		Endpoints: []*pb.AppEndpoint{{Name: "web", Port: 8081, Protocol: "tcp"}},
	}, nil
}

func doRequest(srv *api.Server, method, path string) *httptest.ResponseRecorder {
	req, _ := http.NewRequest(method, path, nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	return w
}

// An operator deploys Pi-hole to a node, watches it come up and removes it,
// entirely through the REST API.
func TestPiholeDeployOverREST(t *testing.T) {
	db, log := newTestDB(t)
	agent := &fakeAppAgent{}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithAppAgent(agent))

	node := &models.Node{Name: "pi-dns", IPAddress: "10.3.0.1", MACAddress: "02:00:00:00:03:01", AgentToken: "a"}
	require.NoError(t, db.DB().Create(node).Error)
	base := "/api/v1/nodes/" + strconv.Itoa(int(node.ID)) + "/apps/pihole"

	rec := doRequest(srv, "GET", base)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"phase":"not_deployed"`)

	// No password given: the controller generates one and returns it once.
	rec = doRequest(srv, "POST", base)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var deployed struct {
		Settings map[string]string `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &deployed))
	assert.Len(t, deployed.Settings["password"], 16)
	require.Len(t, agent.deploys, 1)
	assert.Equal(t, deployed.Settings["password"], agent.deploys[0].Settings["password"])

	rec = doRequest(srv, "GET", base)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"phase":"running"`)
	assert.Contains(t, rec.Body.String(), `"port":8081`)
	assert.NotContains(t, rec.Body.String(), deployed.Settings["password"], "status never repeats the password")

	rec = doRequest(srv, "POST", base)
	assert.Equal(t, http.StatusConflict, rec.Code, "a second deploy conflicts")

	rec = doRequest(srv, "DELETE", base+"?purge=true")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Len(t, agent.removes, 1)
	assert.True(t, agent.removes[0].DeleteData)
}

func TestAppDeployErrorsOverREST(t *testing.T) {
	db, log := newTestDB(t)
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithAppAgent(&fakeAppAgent{}))
	node := &models.Node{Name: "n", IPAddress: "10.3.0.2", MACAddress: "02:00:00:00:03:02", AgentToken: "a"}
	require.NoError(t, db.DB().Create(node).Error)
	id := strconv.Itoa(int(node.ID))

	assert.Equal(t, http.StatusBadRequest, doRequest(srv, "POST", "/api/v1/nodes/"+id+"/apps/nope").Code, "unknown app")
	assert.Equal(t, http.StatusNotFound, doRequest(srv, "POST", "/api/v1/nodes/999/apps/pihole").Code, "unknown node")
	assert.Equal(t, http.StatusBadRequest, doRequest(srv, "GET", "/api/v1/nodes/abc/apps/pihole").Code, "bad node id")
}

func TestAppsNotEnabledWithoutAgent(t *testing.T) {
	db, log := newTestDB(t)
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db)
	assert.Equal(t, http.StatusNotImplemented, doRequest(srv, "GET", "/api/v1/nodes/1/apps/pihole").Code)
}

// A database gets a generated password like Pi-hole does; a web app is given the one the caller chose.
func TestMariaDBPasswordIsGeneratedAndWordPressKeepsTheCallers(t *testing.T) {
	db, log := newTestDB(t)
	agent := &fakeAppAgent{}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithAppAgent(agent))
	node := &models.Node{Name: "db1", IPAddress: "10.3.0.3", MACAddress: "02:00:00:00:03:03", AgentToken: "a"}
	require.NoError(t, db.DB().Create(node).Error)
	id := strconv.Itoa(int(node.ID))

	rec := doRequest(srv, "POST", "/api/v1/nodes/"+id+"/apps/mariadb")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Len(t, agent.deploys[0].Settings["password"], 16)

	agent.mu.Lock()
	agent.deployed = false
	agent.mu.Unlock()
	rec = postJSON(t, srv, "/api/v1/nodes/"+id+"/apps/wordpress",
		map[string]interface{}{"settings": map[string]string{"db_host": "10.3.0.3", "db_password": "chosenpass1"}}, "")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	last := agent.deploys[len(agent.deploys)-1]
	assert.Equal(t, "chosenpass1", last.Settings["db_password"])
	assert.NotContains(t, last.Settings, "password", "no password is invented for an app that does not take one")
}

// A new WordPress site gets an administrator password made by the controller, so its setup page is never left open to
// whoever opens it first. The password is returned once; a site reusing old data already has its administrator.
func TestWordPressAdminPasswordIsGeneratedOnceAndNotForReusedData(t *testing.T) {
	db, log := newTestDB(t)
	agent := &fakeAppAgent{}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithAppAgent(agent))
	node := &models.Node{Name: "web1", IPAddress: "10.3.0.4", MACAddress: "02:00:00:00:03:04", AgentToken: "a"}
	require.NoError(t, db.DB().Create(node).Error)
	path := "/api/v1/nodes/" + strconv.Itoa(int(node.ID)) + "/apps/wordpress"

	rec := postJSON(t, srv, path, map[string]interface{}{"settings": map[string]string{"db_host": "10.3.0.3", "db_password": "chosenpass1"}}, "")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var deployed struct {
		Settings map[string]string `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &deployed))
	assert.Len(t, deployed.Settings["admin_password"], 16)
	assert.Equal(t, deployed.Settings["admin_password"], agent.deploys[0].Settings["admin_password"])

	agent.mu.Lock()
	agent.deployed = false
	agent.mu.Unlock()
	rec = postJSON(t, srv, path, map[string]interface{}{"settings": map[string]string{"db_host": "10.3.0.3", "db_password": "chosenpass1", "existing_data": "reuse"}}, "")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.NotContains(t, agent.deploys[len(agent.deploys)-1].Settings, "admin_password")

	agent.mu.Lock()
	agent.deployed = false
	agent.mu.Unlock()
	rec = postJSON(t, srv, path, map[string]interface{}{"settings": map[string]string{"db_host": "10.3.0.3", "db_password": "chosenpass1", "admin_password": "MyOwnAdminPw1"}}, "")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Equal(t, "MyOwnAdminPw1", agent.deploys[len(agent.deploys)-1].Settings["admin_password"], "a password the caller chose is kept")

	agent.mu.Lock()
	agent.deployed = false
	agent.mu.Unlock()
	rec = postJSON(t, srv, path, map[string]interface{}{"settings": map[string]string{"db_host": "10.3.0.3", "db_password": "chosenpass1", "site_setup": "skip"}}, "")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.NotContains(t, agent.deploys[len(agent.deploys)-1].Settings, "admin_password", "a second web server on the same database leaves the setup to the first")
}

// The Git server's first administrator and the file server's account get passwords made by the controller, returned
// once. Gitea gets one even over kept repositories, because deploying again is how a lost password is replaced.
func TestGitAndFileServerPasswordsAreGenerated(t *testing.T) {
	db, log := newTestDB(t)
	agent := &fakeAppAgent{}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithAppAgent(agent))
	node := &models.Node{Name: "git1", IPAddress: "10.3.0.5", MACAddress: "02:00:00:00:03:05", AgentToken: "a"}
	require.NoError(t, db.DB().Create(node).Error)
	base := "/api/v1/nodes/" + strconv.Itoa(int(node.ID)) + "/apps/"
	again := func() {
		agent.mu.Lock()
		agent.deployed = false
		agent.mu.Unlock()
	}

	rec := doRequest(srv, "POST", base+"gitea")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var deployed struct {
		Settings map[string]string `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &deployed))
	assert.Len(t, deployed.Settings["admin_password"], 16)
	assert.Equal(t, deployed.Settings["admin_password"], agent.deploys[0].Settings["admin_password"])

	again()
	rec = postJSON(t, srv, base+"gitea", map[string]interface{}{"settings": map[string]string{"existing_data": "reuse"}}, "")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Len(t, agent.deploys[len(agent.deploys)-1].Settings["admin_password"], 16, "a new password is made over kept repositories")

	again()
	rec = doRequest(srv, "POST", base+"fileserver")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Len(t, agent.deploys[len(agent.deploys)-1].Settings["password"], 16)
}

// dataRefusingAgent behaves like a node that has data from an earlier deploy: it refuses unless told how to treat it.
type dataRefusingAgent struct {
	fakeAppAgent
}

func (a *dataRefusingAgent) DeployApp(ctx context.Context, n *models.Node, req *pb.DeployAppRequest) error {
	if req.Settings["existing_data"] == "" {
		return status.Error(codes.FailedPrecondition, "existing data: mariadb already has data on this node from an earlier deploy")
	}
	return a.fakeAppAgent.DeployApp(ctx, n, req)
}

// A node with old data refuses a new deploy with a conflict the UI can tell apart; the choice is passed on, and
// reusing the data needs the password it was made with because the controller never kept it.
func TestDeployOverExistingDataOverREST(t *testing.T) {
	db, log := newTestDB(t)
	agent := &dataRefusingAgent{}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithAppAgent(agent))
	node := &models.Node{Name: "db2", IPAddress: "10.3.0.4", MACAddress: "02:00:00:00:03:04", AgentToken: "a"}
	require.NoError(t, db.DB().Create(node).Error)
	path := "/api/v1/nodes/" + strconv.Itoa(int(node.ID)) + "/apps/mariadb"

	rec := doJSON(srv, "POST", path, json.RawMessage(`{"settings":{"password":"a-new-password"}}`))
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "existing_data", body.Code)
	assert.Contains(t, body.Message, "earlier deploy")

	// Reusing without the old password is refused before the node is asked: a made-up one would never open the data.
	rec = doJSON(srv, "POST", path, json.RawMessage(`{"settings":{"existing_data":"reuse"}}`))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Empty(t, agent.deploys)

	rec = doJSON(srv, "POST", path, json.RawMessage(`{"settings":{"existing_data":"reuse","password":"the-old-password"}}`))
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Len(t, agent.deploys, 1)
	assert.Equal(t, "reuse", agent.deploys[0].Settings["existing_data"])
	assert.Equal(t, "the-old-password", agent.deploys[0].Settings["password"])

	// Starting fresh needs no old password: a new one is made as usual.
	agent.deployed = false
	rec = doJSON(srv, "POST", path, json.RawMessage(`{"settings":{"existing_data":"move_aside"}}`))
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Len(t, agent.deploys[1].Settings["password"], 16)
}
