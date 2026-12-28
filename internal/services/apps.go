package services

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// AppAgent is what AppService needs from a node's agent. The agent client
// implements it; tests use a fake.
type AppAgent interface {
	DeployApp(ctx context.Context, node *models.Node, req *pb.DeployAppRequest) error
	RemoveApp(ctx context.Context, node *models.Node, req *pb.RemoveAppRequest) error
	AppStatus(ctx context.Context, node *models.Node, app string) (*pb.GetAppStatusResponse, error)
}

// generatesPassword lists the apps whose "password" setting is made up for the
// user when they leave it out.
var generatesPassword = map[string]bool{"pihole": true, "mariadb": true, "fileserver": true}

// AppService deploys catalog apps (such as Pi-hole) onto nodes through their
// agents. The agent is the source of truth for what is running, so the
// controller keeps no state of its own about apps.
type AppService struct {
	db    *storage.Database
	agent AppAgent
}

// NewAppService creates an app service.
func NewAppService(db *storage.Database, agent AppAgent) *AppService {
	return &AppService{db: db, agent: agent}
}

func (s *AppService) node(id uint) (*models.Node, error) {
	var node models.Node
	if err := s.db.DB().First(&node, id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("%w: node %d", ErrNotFound, id)
		}
		return nil, err
	}
	return &node, nil
}

// ErrExistingData is the node's refusal to deploy an app over data an earlier deploy left behind. It is a conflict,
// and callers can tell it from other conflicts: the answer is to choose between reusing the data (with the password it
// was made with) and moving it aside.
var ErrExistingData = errors.New("existing data")

// existingDataMarker starts the agent's refusal message (see internal/agent/appdata.go).
const existingDataMarker = "existing data:"

type existingDataError struct{ msg string }

func (e existingDataError) Error() string { return e.msg }
func (e existingDataError) Is(target error) bool {
	return target == ErrExistingData || target == ErrConflict
}

// agentError turns an agent failure into the matching service error, so a
// bad request is a 400 and a busy node is a 409 rather than a 502.
func agentError(err error) error {
	// The agent client wraps the gRPC error with context, so unwrap to the status.
	var rpc interface{ GRPCStatus() *status.Status }
	if errors.As(err, &rpc) {
		st := rpc.GRPCStatus()
		switch st.Code() {
		case codes.InvalidArgument:
			return fmt.Errorf("%w: %s", ErrInvalidInput, st.Message())
		case codes.FailedPrecondition:
			if strings.HasPrefix(st.Message(), existingDataMarker) {
				return existingDataError{msg: st.Message()}
			}
			return fmt.Errorf("%w: %s", ErrConflict, st.Message())
		}
	}
	return fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
}

// settingExistingData is the deploy setting that chooses what happens to data an earlier deploy left on the node:
// "reuse" or "move_aside". The agent takes it out before the app sees its settings.
const settingExistingData = "existing_data"

// Deploy starts deploying an app on a node and returns the settings that were
// used. A missing password is generated; it is returned here once and is not
// stored, so the caller must show it to the user.
func (s *AppService) Deploy(ctx context.Context, nodeID uint, app string, settings map[string]string) (map[string]string, error) {
	node, err := s.node(nodeID)
	if err != nil {
		return nil, err
	}
	used := make(map[string]string, len(settings)+1)
	for k, v := range settings {
		used[k] = v
	}
	if used[settingExistingData] == "reuse" && generatesPassword[app] && used["password"] == "" {
		// A new password would not open the old data, and the controller does not keep the old one.
		return nil, fmt.Errorf("%w: the password the existing data was made with is needed to reuse it", ErrInvalidInput)
	}
	if generatesPassword[app] && used["password"] == "" {
		pw, err := randomPassword()
		if err != nil {
			return nil, err
		}
		used["password"] = pw
	}
	if app == "wordpress" && used["admin_password"] == "" && used[settingExistingData] != "reuse" && used["site_setup"] != "skip" {
		// A new site is open to whoever finishes its setup page first, so the agent finishes it with a password made
		// here. It comes back once, like the others, and is not stored. Reused data already has its administrator.
		pw, err := randomPassword()
		if err != nil {
			return nil, err
		}
		used["admin_password"] = pw
	}
	if app == "gitea" && used["admin_password"] == "" {
		// The first administrator is made with a password made here, which comes back once like the others and is not
		// stored. A removal that kept the repositories and a new deploy over them sets it again, so a lost one is recoverable.
		pw, err := randomPassword()
		if err != nil {
			return nil, err
		}
		used["admin_password"] = pw
	}
	if err := s.agent.DeployApp(ctx, node, &pb.DeployAppRequest{App: app, Settings: used}); err != nil {
		return nil, agentError(err)
	}
	return used, nil
}

// Remove starts removing an app from a node.
func (s *AppService) Remove(ctx context.Context, nodeID uint, app string, deleteData bool) error {
	node, err := s.node(nodeID)
	if err != nil {
		return err
	}
	if err := s.agent.RemoveApp(ctx, node, &pb.RemoveAppRequest{App: app, DeleteData: deleteData}); err != nil {
		return agentError(err)
	}
	return nil
}

// Status reports an app's state on a node.
func (s *AppService) Status(ctx context.Context, nodeID uint, app string) (*pb.GetAppStatusResponse, error) {
	node, err := s.node(nodeID)
	if err != nil {
		return nil, err
	}
	resp, err := s.agent.AppStatus(ctx, node, app)
	if err != nil {
		return nil, agentError(err)
	}
	return resp, nil
}

// randomPassword returns 16 characters from a case-insensitive alphabet that
// is easy to read out and type.
func randomPassword() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate password: %w", err)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)[:16], nil
}
