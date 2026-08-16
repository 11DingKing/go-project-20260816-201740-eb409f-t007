package service

import (
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"

	"ejina-gridops/internal/config"
	"ejina-gridops/internal/dispatch"
	"ejina-gridops/internal/domain"
	"ejina-gridops/internal/store"
)

// Service-level sentinel errors.
var (
	ErrInsufficientParts = errors.New("insufficient parts")
	ErrCabinLocked       = errors.New("cabin locked by black-start drill")
	ErrReviewFailed      = errors.New("review data not qualified")
	ErrTeamNotAssigned   = errors.New("team not assigned to this order")
	ErrLoadSwitchTimeout = errors.New("load switch deadline exceeded")
	ErrNoIdleTeam        = errors.New("no idle team available")
)

// CreateWorkOrderInput holds the parameters for creating a work order.
type CreateWorkOrderInput struct {
	EquipmentID          string
	FaultType            domain.FaultType
	VoltageDeviationPct  float64
	TemperatureExcess    float64
	CommInterruptMinutes int
	Description          string
	RequestID            string
}

// RegisterEquipmentInput holds parameters for registering equipment.
type RegisterEquipmentInput struct {
	ID          string
	Name        string
	Type        domain.EquipmentType
	Lat         float64
	Lng         float64
	CabinNumber string
}

// RegisterTeamInput holds parameters for registering a team.
type RegisterTeamInput struct {
	ID   string
	Name string
	Type domain.TeamType
	Lat  float64
	Lng  float64
}

// Service is the application orchestration layer. It coordinates the store,
// parts inventory, dispatcher, black-start coordinator, and escalation
// monitor to implement the full work-order lifecycle.
type Service struct {
	mu          sync.Mutex
	store       *store.Store
	parts       *store.PartsInventory
	dispatcher  *dispatch.Dispatcher
	coordinator *BlackStartCoordinator
	monitor     *EscalationMonitor
	cfg         *config.Config
}

// New creates a Service with all its collaborators wired together.
func New(s *store.Store, parts *store.PartsInventory, disp *dispatch.Dispatcher, cfg *config.Config) *Service {
	coord := NewBlackStartCoordinator(s)
	mon := NewEscalationMonitor(s, disp, cfg, coord)
	return &Service{
		store:       s,
		parts:       parts,
		dispatcher:  disp,
		coordinator: coord,
		monitor:     mon,
		cfg:         cfg,
	}
}

// Monitor returns the escalation monitor so the caller can start it.
func (svc *Service) Monitor() *EscalationMonitor {
	return svc.monitor
}

// Coordinator returns the black-start coordinator.
func (svc *Service) Coordinator() *BlackStartCoordinator {
	return svc.coordinator
}

// generateID produces a short unique identifier with the given prefix.
func generateID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s-%x", prefix, b)
}

// RegisterEquipment creates or replaces an equipment record.
func (svc *Service) RegisterEquipment(in RegisterEquipmentInput) (domain.Equipment, error) {
	if in.ID == "" || in.Type == "" {
		return domain.Equipment{}, fmt.Errorf("%w: id and type required", domain.ErrInvalidArgument)
	}
	e := &domain.Equipment{
		ID:          in.ID,
		Name:        in.Name,
		Type:        in.Type,
		Location:    domain.Location{Lat: in.Lat, Lng: in.Lng},
		CabinNumber: in.CabinNumber,
	}
	if err := svc.store.SaveEquipment(e); err != nil {
		return domain.Equipment{}, err
	}
	return *e, nil
}

// RegisterTeam creates or replaces a team record.
func (svc *Service) RegisterTeam(in RegisterTeamInput) (domain.Team, error) {
	if in.ID == "" || in.Type == "" {
		return domain.Team{}, fmt.Errorf("%w: id and type required", domain.ErrInvalidArgument)
	}
	t := &domain.Team{
		ID:       in.ID,
		Name:     in.Name,
		Type:     in.Type,
		Location: domain.Location{Lat: in.Lat, Lng: in.Lng},
		Status:   domain.TeamIdle,
	}
	if err := svc.store.SaveTeam(t); err != nil {
		return domain.Team{}, err
	}
	return *t, nil
}

// RegisterParts adds spare-parts stock for a cabin.
func (svc *Service) RegisterParts(cabin, part string, count int) error {
	if cabin == "" || part == "" || count <= 0 {
		return fmt.Errorf("%w: cabin, part and positive count required", domain.ErrInvalidArgument)
	}
	svc.parts.Register(cabin, part, count)
	return nil
}

// CreateWorkOrder creates a work order from a fault report, classifies the
// severity, and auto-dispatches urgent+ orders to the nearest inspection
// team. If a black-start drill is active on the cabin, normal-severity
// inspection orders are suspended immediately.
func (svc *Service) CreateWorkOrder(in CreateWorkOrderInput) (domain.WorkOrder, error) {
	svc.mu.Lock()
	defer svc.mu.Unlock()

	// Idempotency: return existing order if request ID matches.
	if in.RequestID != "" {
		if existing, ok := svc.store.GetWorkOrderByRequest(in.RequestID); ok {
			return existing, nil
		}
	}

	eq, err := svc.store.GetEquipment(in.EquipmentID)
	if err != nil {
		return domain.WorkOrder{}, err
	}

	report := domain.FaultReport{
		EquipmentID:          in.EquipmentID,
		FaultType:            in.FaultType,
		VoltageDeviationPct:  in.VoltageDeviationPct,
		TemperatureExcess:    in.TemperatureExcess,
		CommInterruptMinutes: in.CommInterruptMinutes,
		Description:          in.Description,
	}
	severity := domain.ClassifySeverity(report)

	now := time.Now()
	wo := &domain.WorkOrder{
		ID:                   generateID("WO"),
		EquipmentID:          in.EquipmentID,
		EquipmentType:        eq.Type,
		CabinNumber:          eq.CabinNumber,
		FaultType:            in.FaultType,
		Severity:             severity,
		State:                domain.StateCreated,
		Description:          in.Description,
		VoltageDeviationPct:  in.VoltageDeviationPct,
		TemperatureExcess:    in.TemperatureExcess,
		CommInterruptMinutes: in.CommInterruptMinutes,
		CreatedAt:            now,
		UpdatedAt:            now,
		RequestID:            in.RequestID,
	}

	// Auto-dispatch urgent and above.
	if severity.RequiresAutoDispatch() {
		team, err := svc.dispatcher.FindNearestIdleTeam(eq.Location, domain.TeamInspection)
		if err != nil {
			// No idle team: keep order in Created state for manual dispatch.
			wo.State = domain.StateCreated
		} else {
			if err := svc.dispatcher.AssignTeam(team.ID, wo.ID); err != nil {
				return domain.WorkOrder{}, err
			}
			wo.TeamID = team.ID
			wo.State = domain.StateDispatched
			wo.DispatchedAt = &now
		}
	}

	if err := svc.store.SaveWorkOrder(wo); err != nil {
		return domain.WorkOrder{}, err
	}

	// Black-start suspension: if a drill is active on this cabin and the
	// order is a regular (normal-severity) inspection, suspend immediately.
	if wo.CabinNumber != "" && wo.Severity == domain.SeverityNormal {
		if drill, ok := svc.store.GetActiveDrillByCabin(wo.CabinNumber); ok {
			if err := wo.Suspend(); err != nil {
				return domain.WorkOrder{}, err
			}
			drill.AddSuspendedOrder(wo.ID)
			_ = svc.store.UpdateDrill(drill.ID, func(d *domain.BlackStartDrill) error {
				d.SuspendedOrders = drill.SuspendedOrders
				return nil
			})
			_ = svc.store.SaveWorkOrder(wo)
		}
	}

	return *wo, nil
}

// AcceptWorkOrder transitions a dispatched or escalated order to Accepted.
// The team is already assigned (during auto-dispatch for Dispatched orders,
// or by the escalation monitor for Escalated orders), so this method only
// validates the accepting team and transitions state.
func (svc *Service) AcceptWorkOrder(orderID, teamID string) error {
	now := time.Now()
	return svc.store.UpdateWorkOrder(orderID, func(w *domain.WorkOrder) error {
		if w.State != domain.StateDispatched && w.State != domain.StateEscalated {
			return fmt.Errorf("%w: cannot accept from %s", domain.ErrInvalidTransition, w.State)
		}
		expectedTeam := w.TeamID
		if w.State == domain.StateEscalated {
			expectedTeam = w.BackupTeamID
		}
		if teamID != expectedTeam {
			return fmt.Errorf("%w: team %s is not the assigned team", ErrTeamNotAssigned, teamID)
		}
		w.AcceptedAt = &now
		return w.Transition(domain.StateAccepted)
	})
}

// CollectParts locks the requested spare parts and transitions to
// PartsCollected. The cabin number determines which inventory to draw from.
func (svc *Service) CollectParts(orderID, teamID string, parts map[string]int) error {
	if err := svc.parts.Lock(svc.cabinForOrder(orderID), parts); err != nil {
		return fmt.Errorf("%w: %v", ErrInsufficientParts, err)
	}
	if err := svc.store.UpdateWorkOrder(orderID, func(w *domain.WorkOrder) error {
		if w.TeamID != teamID && w.BackupTeamID != teamID {
			svc.parts.Release(w.CabinNumber, parts)
			return fmt.Errorf("%w: team %s not assigned", ErrTeamNotAssigned, teamID)
		}
		if err := w.Transition(domain.StatePartsCollected); err != nil {
			svc.parts.Release(w.CabinNumber, parts)
			return err
		}
		w.LockedParts = parts
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// StartDisposal transitions from PartsCollected to Disposing.
func (svc *Service) StartDisposal(orderID, teamID string) error {
	return svc.store.UpdateWorkOrder(orderID, func(w *domain.WorkOrder) error {
		if w.TeamID != teamID && w.BackupTeamID != teamID {
			return fmt.Errorf("%w: team %s not assigned", ErrTeamNotAssigned, teamID)
		}
		return w.Transition(domain.StateDisposing)
	})
}

// SubmitData records the field team's detection data and disposal conclusion
// and transitions to DataSubmitted.
func (svc *Service) SubmitData(orderID, teamID, detectionData, conclusion string) error {
	return svc.store.UpdateWorkOrder(orderID, func(w *domain.WorkOrder) error {
		if w.TeamID != teamID && w.BackupTeamID != teamID {
			return fmt.Errorf("%w: team %s not assigned", ErrTeamNotAssigned, teamID)
		}
		if err := w.Transition(domain.StateDataSubmitted); err != nil {
			return err
		}
		w.DetectionData = detectionData
		w.DisposalConclusion = conclusion
		return nil
	})
}

// ReviewWorkOrder evaluates submitted data. If approved the order moves to
// Reviewed; if rejected it returns to Disposing for rework.
func (svc *Service) ReviewWorkOrder(orderID string, approved bool, notes string) error {
	return svc.store.UpdateWorkOrder(orderID, func(w *domain.WorkOrder) error {
		if w.State != domain.StateDataSubmitted {
			return fmt.Errorf("%w: cannot review from %s", domain.ErrInvalidTransition, w.State)
		}
		w.ReviewNotes = notes
		if approved {
			w.ReviewApproved = true
			return w.Transition(domain.StateReviewed)
		}
		w.ReviewApproved = false
		return w.Transition(domain.StateDisposing)
	})
}

// CloseWorkOrder finalises a reviewed order, releases the team, and confirms
// parts consumption.
func (svc *Service) CloseWorkOrder(orderID string) error {
	var wo domain.WorkOrder
	var err error
	wo, err = svc.store.GetWorkOrder(orderID)
	if err != nil {
		return err
	}
	err = svc.store.UpdateWorkOrder(orderID, func(w *domain.WorkOrder) error {
		if err := w.Transition(domain.StateClosed); err != nil {
			return err
		}
		now := time.Now()
		w.CompletedAt = &now
		return nil
	})
	if err != nil {
		return err
	}
	// Release the assigned team.
	teamID := wo.TeamID
	if wo.BackupTeamID != "" && wo.Escalated {
		teamID = wo.BackupTeamID
	}
	// Confirm parts consumption on successful close.
	if wo.LockedParts != nil && wo.CabinNumber != "" {
		svc.parts.Confirm(wo.CabinNumber, wo.LockedParts)
	}
	if teamID != "" {
		_ = svc.dispatcher.ReleaseTeam(teamID)
	}
	return nil
}

// FailRepair marks a disposal as failed, generates a retrospective review
// work order, and records a load-switch deadline. The dispatcher must call
// SwitchLoad within the configured timeout to maintain power continuity.
func (svc *Service) FailRepair(orderID, reason string) (domain.WorkOrder, error) {
	var parent domain.WorkOrder
	var err error
	err = svc.store.UpdateWorkOrder(orderID, func(w *domain.WorkOrder) error {
		if err := w.Transition(domain.StateFailed); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return domain.WorkOrder{}, err
	}
	parent, _ = svc.store.GetWorkOrder(orderID)

	// Generate retrospective review work order (复盘工单).
	now := time.Now()
	reviewWO := &domain.WorkOrder{
		ID:            generateID("RV"),
		EquipmentID:   parent.EquipmentID,
		EquipmentType: parent.EquipmentType,
		CabinNumber:   parent.CabinNumber,
		FaultType:     parent.FaultType,
		Severity:      domain.SeverityNormal,
		State:         domain.StateCreated,
		Description:   fmt.Sprintf("复盘工单: parent=%s reason=%s", parent.ID, reason),
		IsReviewOrder: true,
		ParentOrderID: parent.ID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := svc.store.SaveWorkOrder(reviewWO); err != nil {
		return domain.WorkOrder{}, err
	}

	// Link review order to parent.
	_ = svc.store.UpdateWorkOrder(orderID, func(w *domain.WorkOrder) error {
		w.ReviewOrderID = reviewWO.ID
		return nil
	})

	// Notify about the failure and the load-switch deadline.
	deadline := time.Now().Add(time.Duration(svc.cfg.Dispatch.LoadSwitchTimeoutMinutes) * time.Minute)
	_ = svc.store.AddNotification(domain.Notification{
		ID:          generateID("NTF"),
		Type:        domain.NotifyLoadSwitch,
		Message:     fmt.Sprintf("Repair failed for %s; load switch required by %s", orderID, deadline.Format(time.RFC3339)),
		WorkOrderID: orderID,
	})

	// Release locked parts back to inventory since disposal failed.
	if parent.LockedParts != nil && parent.CabinNumber != "" {
		svc.parts.Release(parent.CabinNumber, parent.LockedParts)
	}

	// Release the team.
	teamID := parent.TeamID
	if parent.BackupTeamID != "" && parent.Escalated {
		teamID = parent.BackupTeamID
	}
	if teamID != "" {
		_ = svc.dispatcher.ReleaseTeam(teamID)
	}

	return *reviewWO, nil
}

// SwitchLoad performs the load transfer to a backup storage unit and closes
// the failed parent order.
func (svc *Service) SwitchLoad(orderID, backupUnitID string) error {
	return svc.store.UpdateWorkOrder(orderID, func(w *domain.WorkOrder) error {
		if w.State != domain.StateFailed {
			return fmt.Errorf("%w: can only switch load for failed orders (state=%s)", domain.ErrInvalidTransition, w.State)
		}
		w.LoadSwitched = true
		now := time.Now()
		w.LoadSwitchedAt = &now
		w.BackupUnitID = backupUnitID
		return w.Transition(domain.StateClosed)
	})
}

// StartDrill begins a black-start drill on a cabin, suspending regular
// inspection orders.
func (svc *Service) StartDrill(cabinNumber string) (domain.BlackStartDrill, error) {
	return svc.coordinator.StartDrill(cabinNumber)
}

// StopDrill ends a drill and auto-resumes suspended orders.
func (svc *Service) StopDrill(drillID string) error {
	return svc.coordinator.StopDrill(drillID)
}

// GetWorkOrder returns a copy of the work order.
func (svc *Service) GetWorkOrder(id string) (domain.WorkOrder, error) {
	return svc.store.GetWorkOrder(id)
}

// ListWorkOrders returns all work orders.
func (svc *Service) ListWorkOrders() []domain.WorkOrder {
	return svc.store.ListWorkOrders()
}

// ListEquipment returns all equipment.
func (svc *Service) ListEquipment() []domain.Equipment {
	return svc.store.ListEquipment()
}

// ListTeams returns all teams.
func (svc *Service) ListTeams() []domain.Team {
	return svc.store.ListTeams()
}

// ListDrills returns all drills.
func (svc *Service) ListDrills() []domain.BlackStartDrill {
	return svc.store.ListDrills()
}

// ListNotifications returns all notifications.
func (svc *Service) ListNotifications() []domain.Notification {
	return svc.store.ListNotifications()
}

// PartsSnapshot returns the current parts inventory snapshot.
func (svc *Service) PartsSnapshot() map[string]map[string]int {
	return svc.parts.StockSnapshot()
}

// cabinForOrder looks up the cabin number for an order.
func (svc *Service) cabinForOrder(orderID string) string {
	wo, err := svc.store.GetWorkOrder(orderID)
	if err != nil {
		return ""
	}
	return wo.CabinNumber
}
