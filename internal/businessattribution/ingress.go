package businessattribution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const IngressStateSchemaVersion = 1

type PrivateMessageEvent struct {
	EventID             string    `json:"event_id"`
	Provider            string    `json:"provider"`
	ConversationID      string    `json:"conversation_id"`
	Private             bool      `json:"private"`
	SenderID            string    `json:"sender_id"`
	SenderName          string    `json:"sender_name"`
	MessageID           string    `json:"message_id"`
	Ordinal             int64     `json:"ordinal,omitempty"`
	MessageType         string    `json:"message_type"`
	Text                string    `json:"text,omitempty"`
	PictureDownloadCode string    `json:"picture_download_code,omitempty"`
	RobotCode           string    `json:"robot_code,omitempty"`
	ReceivedAt          time.Time `json:"received_at"`
}

type PendingTrigger struct {
	ConversationID string    `json:"conversation_id"`
	SenderID       string    `json:"sender_id"`
	SenderName     string    `json:"sender_name"`
	MessageID      string    `json:"message_id"`
	Text           string    `json:"text"`
	Ordinal        int64     `json:"ordinal"`
	ExpectedRows   int       `json:"expected_rows"`
	ArmedAt        time.Time `json:"armed_at"`
}

type IngressState struct {
	SchemaVersion   int                       `json:"schema_version"`
	Pending         map[string]PendingTrigger `json:"pending"`
	LastOrdinal     map[string]int64          `json:"last_ordinal"`
	HandledEventIDs map[string]time.Time      `json:"handled_event_ids"`
	UpdatedAt       time.Time                 `json:"updated_at"`
}

func NewIngressState() *IngressState {
	return &IngressState{
		SchemaVersion:   IngressStateSchemaVersion,
		Pending:         map[string]PendingTrigger{},
		LastOrdinal:     map[string]int64{},
		HandledEventIDs: map[string]time.Time{},
	}
}

func LoadIngressState(path string) (*IngressState, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return NewIngressState(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read ingress state: %w", err)
	}
	var state IngressState
	if err := decodeStrictJSON(raw, &state); err != nil {
		return nil, fmt.Errorf("decode ingress state: %w", err)
	}
	if state.SchemaVersion != IngressStateSchemaVersion {
		return nil, workflowError(CodeStateInvalid, "unsupported ingress state schema", fmt.Sprintf(
			"got %d want %d", state.SchemaVersion, IngressStateSchemaVersion,
		))
	}
	if state.Pending == nil {
		state.Pending = map[string]PendingTrigger{}
	}
	if state.LastOrdinal == nil {
		state.LastOrdinal = map[string]int64{}
	}
	if state.HandledEventIDs == nil {
		state.HandledEventIDs = map[string]time.Time{}
	}
	return &state, nil
}

func SaveIngressState(path string, state *IngressState) error {
	if state == nil {
		return workflowError(CodeStateInvalid, "cannot save nil ingress state")
	}
	state.SchemaVersion = IngressStateSchemaVersion
	return savePrivateJSON(path, state)
}

type IngressConfig struct {
	AuthorizedSenderIDs              []string      `json:"authorized_sender_ids"`
	AuthorizedPrivateConversationIDs []string      `json:"authorized_private_conversation_ids"`
	GroupConversationID              string        `json:"group_conversation_id"`
	TriggerTTL                       time.Duration `json:"-"`
	TriggerTTLSeconds                int           `json:"trigger_ttl_seconds,omitempty"`
	MinimumOCRConfidence             float64       `json:"minimum_ocr_confidence"`
}

type IngressOutcome string

const (
	IngressArmed         IngressOutcome = "armed"
	IngressImageAccepted IngressOutcome = "image_accepted"
	IngressIgnored       IngressOutcome = "ignored"
	IngressRejected      IngressOutcome = "rejected"
)

type IngressResult struct {
	Outcome    IngressOutcome  `json:"outcome"`
	Reason     string          `json:"reason,omitempty"`
	Pending    *PendingTrigger `json:"pending,omitempty"`
	BatchDraft *BatchDraft     `json:"batch_draft,omitempty"`
}

type DownloadedImage struct {
	Path        string `json:"path"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	Ref         string `json:"ref"`
}

type ImageDownloader interface {
	Download(ctx context.Context, event PrivateMessageEvent) (DownloadedImage, error)
}

type OCRDocument struct {
	Engine        string           `json:"engine"`
	Observations  []OCRObservation `json:"observations"`
	UnknownFields []string         `json:"unknown_fields,omitempty"`
}

type OCRObservation struct {
	Text       string  `json:"text"`
	Confidence float64 `json:"confidence"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	Width      float64 `json:"width"`
	Height     float64 `json:"height"`
}

type ImageOCR interface {
	Recognize(ctx context.Context, image DownloadedImage) (OCRDocument, error)
}

type TableColumn struct {
	Key    string `json:"key"`
	Header string `json:"header"`
}

type TableSchema struct {
	Columns []TableColumn `json:"columns"`
}

type OCRFieldRow struct {
	Seq        int     `json:"seq"`
	Region     string  `json:"region"`
	Project    string  `json:"project"`
	Partner    string  `json:"partner"`
	Confidence float64 `json:"confidence"`
	RawText    string  `json:"raw_text"`
}

type BatchDraft struct {
	BatchID       string          `json:"batch_id"`
	Source        BatchSource     `json:"source"`
	ExpectedRows  int             `json:"expected_rows"`
	OCREngine     string          `json:"ocr_engine"`
	Rows          []OCRFieldRow   `json:"rows"`
	UnknownFields []string        `json:"unknown_fields,omitempty"`
	CapturedAt    time.Time       `json:"captured_at"`
	Image         DownloadedImage `json:"image"`
}

type PrivateBatchIngress struct {
	Config     IngressConfig
	State      *IngressState
	Downloader ImageDownloader
	OCR        ImageOCR
	Table      TableSchema
	Now        func() time.Time
}

func (i *PrivateBatchIngress) now() time.Time {
	if i.Now != nil {
		return i.Now().UTC()
	}
	return time.Now().UTC()
}

func (i *PrivateBatchIngress) Handle(ctx context.Context, event PrivateMessageEvent) (IngressResult, error) {
	if err := i.validateConfig(); err != nil {
		return IngressResult{}, err
	}
	if i.State == nil {
		i.State = NewIngressState()
	}
	if err := normalizeEvent(&event, i.now(), i.State); err != nil {
		return IngressResult{}, err
	}
	if i.State.HandledEventIDs[event.EventID].IsZero() == false {
		return IngressResult{Outcome: IngressIgnored, Reason: "duplicate event"}, nil
	}
	i.cleanupHandled(i.now())

	pending, hasPending := i.State.Pending[event.ConversationID]
	if hasPending && event.ReceivedAt.Sub(pending.ArmedAt) > i.Config.effectiveTriggerTTL() {
		delete(i.State.Pending, event.ConversationID)
		count, exactTrigger := triggerCount(event.Text)
		if event.MessageType != "text" || !exactTrigger || count <= 0 || !i.authorized(event) {
			return i.finishRejected(event, "trigger expired before image arrived")
		}
		hasPending = false
	}
	if hasPending {
		if !sameSender(pending, event) || event.Ordinal != pending.Ordinal+1 || event.MessageType != "picture" || strings.TrimSpace(event.PictureDownloadCode) == "" {
			delete(i.State.Pending, event.ConversationID)
			return i.finishRejected(event, "event immediately after trigger was not the authorized detail image")
		}
		return i.acceptImage(ctx, event, pending)
	}

	if !i.authorized(event) {
		return IngressResult{Outcome: IngressIgnored, Reason: "sender or conversation is not authorized"}, nil
	}
	count, ok := triggerCount(event.Text)
	if event.MessageType != "text" || !ok {
		return IngressResult{Outcome: IngressIgnored, Reason: "fixed trigger not matched"}, nil
	}
	trigger := PendingTrigger{
		ConversationID: event.ConversationID,
		SenderID:       event.SenderID,
		SenderName:     event.SenderName,
		MessageID:      event.MessageID,
		Text:           event.Text,
		Ordinal:        event.Ordinal,
		ExpectedRows:   count,
		ArmedAt:        event.ReceivedAt,
	}
	i.State.Pending[event.ConversationID] = trigger
	i.markHandled(event)
	return IngressResult{Outcome: IngressArmed, Pending: &trigger}, nil
}

func (i *PrivateBatchIngress) validateConfig() error {
	var issues []string
	if len(i.Config.AuthorizedSenderIDs) == 0 {
		issues = append(issues, "at least one authorized sender id is required")
	}
	if i.Config.effectiveTriggerTTL() <= 0 {
		issues = append(issues, "trigger TTL must be positive")
	}
	if i.Config.MinimumOCRConfidence <= 0 || i.Config.MinimumOCRConfidence > 1 || math.IsNaN(i.Config.MinimumOCRConfidence) {
		issues = append(issues, "minimum OCR confidence must be greater than 0 and at most 1")
	}
	if strings.TrimSpace(i.Config.GroupConversationID) == "" {
		issues = append(issues, "group conversation id is required")
	}
	if i.Downloader == nil {
		issues = append(issues, "image downloader is required")
	}
	if i.OCR == nil {
		issues = append(issues, "OCR provider is required")
	}
	if err := validateTableSchema(i.Table); err != nil {
		issues = append(issues, err.Error())
	}
	if len(issues) > 0 {
		return workflowError(CodeInvalidInput, "invalid private image ingress config", issues...)
	}
	return nil
}

func (c IngressConfig) effectiveTriggerTTL() time.Duration {
	if c.TriggerTTL > 0 {
		return c.TriggerTTL
	}
	return time.Duration(c.TriggerTTLSeconds) * time.Second
}

func (i *PrivateBatchIngress) authorized(event PrivateMessageEvent) bool {
	if !event.Private || event.SenderName != WangJiumeiName {
		return false
	}
	if !containsTrimmed(i.Config.AuthorizedSenderIDs, event.SenderID) {
		return false
	}
	return len(i.Config.AuthorizedPrivateConversationIDs) == 0 || containsTrimmed(i.Config.AuthorizedPrivateConversationIDs, event.ConversationID)
}

func (i *PrivateBatchIngress) acceptImage(ctx context.Context, event PrivateMessageEvent, pending PendingTrigger) (IngressResult, error) {
	image, err := i.Downloader.Download(ctx, event)
	if err != nil {
		return IngressResult{}, fmt.Errorf("download detail image: %w", err)
	}
	document, err := i.OCR.Recognize(ctx, image)
	if err != nil {
		return IngressResult{}, fmt.Errorf("recognize detail image: %w", err)
	}
	rows, err := ExtractTable(document, i.Table, pending.ExpectedRows, i.Config.MinimumOCRConfidence)
	if err != nil {
		return IngressResult{}, err
	}
	delete(i.State.Pending, event.ConversationID)
	i.markHandled(event)
	now := i.now()
	draft := &BatchDraft{
		BatchID: triggerBatchID(pending.MessageID, pending.ArmedAt),
		Source: BatchSource{
			PrivateConversationID: pending.ConversationID,
			Private:               true,
			SenderID:              pending.SenderID,
			SenderName:            pending.SenderName,
			TriggerMessageID:      pending.MessageID,
			TriggerSequence:       int(pending.Ordinal),
			TriggerText:           pending.Text,
			ImageMessageID:        event.MessageID,
			ImageSequence:         int(event.Ordinal),
			ImageRef:              image.Ref,
			GroupConversationID:   i.Config.GroupConversationID,
			ReceivedAt:            pending.ArmedAt,
		},
		ExpectedRows:  pending.ExpectedRows,
		OCREngine:     document.Engine,
		Rows:          rows,
		UnknownFields: document.UnknownFields,
		CapturedAt:    now,
		Image:         image,
	}
	return IngressResult{Outcome: IngressImageAccepted, BatchDraft: draft}, nil
}

func (i *PrivateBatchIngress) finishRejected(event PrivateMessageEvent, reason string) (IngressResult, error) {
	i.markHandled(event)
	return IngressResult{Outcome: IngressRejected, Reason: reason}, nil
}

func (i *PrivateBatchIngress) markHandled(event PrivateMessageEvent) {
	i.State.HandledEventIDs[event.EventID] = i.now()
	i.State.UpdatedAt = i.now()
}

func (i *PrivateBatchIngress) cleanupHandled(now time.Time) {
	cutoff := now.Add(-48 * time.Hour)
	for id, at := range i.State.HandledEventIDs {
		if at.Before(cutoff) {
			delete(i.State.HandledEventIDs, id)
		}
	}
}

func normalizeEvent(event *PrivateMessageEvent, now time.Time, state *IngressState) error {
	event.EventID = strings.TrimSpace(event.EventID)
	event.ConversationID = strings.TrimSpace(event.ConversationID)
	event.SenderID = strings.TrimSpace(event.SenderID)
	event.SenderName = strings.TrimSpace(event.SenderName)
	event.MessageID = strings.TrimSpace(event.MessageID)
	event.MessageType = strings.ToLower(strings.TrimSpace(event.MessageType))
	event.PictureDownloadCode = strings.TrimSpace(event.PictureDownloadCode)
	if event.EventID == "" {
		event.EventID = event.MessageID
	}
	issues := []string{}
	if event.ConversationID == "" {
		issues = append(issues, "conversation_id is required")
	}
	if event.SenderID == "" {
		issues = append(issues, "sender_id is required")
	}
	if event.MessageID == "" {
		issues = append(issues, "message_id is required")
	}
	if event.EventID == "" {
		issues = append(issues, "event_id or message_id is required")
	}
	if event.MessageType != "text" && event.MessageType != "picture" {
		issues = append(issues, "message_type must be text or picture")
	}
	if event.ReceivedAt.IsZero() {
		event.ReceivedAt = now
	} else {
		event.ReceivedAt = event.ReceivedAt.UTC()
	}
	if event.Ordinal <= 0 {
		event.Ordinal = state.LastOrdinal[event.ConversationID] + 1
	}
	if event.Ordinal > state.LastOrdinal[event.ConversationID] {
		state.LastOrdinal[event.ConversationID] = event.Ordinal
	}
	if len(issues) > 0 {
		return workflowError(CodeInvalidInput, "invalid private message event", issues...)
	}
	return nil
}

func sameSender(pending PendingTrigger, event PrivateMessageEvent) bool {
	return pending.ConversationID == event.ConversationID && pending.SenderID == event.SenderID
}

func triggerCount(text string) (int, bool) {
	match := triggerPattern.FindStringSubmatch(strings.TrimSpace(text))
	if match == nil {
		return 0, false
	}
	count, err := strconv.Atoi(match[1])
	if err != nil || count <= 0 {
		return 0, false
	}
	return count, true
}

func triggerBatchID(messageID string, at time.Time) string {
	sum := sha256.Sum256([]byte(messageID))
	date := at.Format("20060102")
	return fmt.Sprintf("wang-jiumei-%s-%s", date, hex.EncodeToString(sum[:5]))
}

func containsTrimmed(values []string, target string) bool {
	target = strings.TrimSpace(target)
	for _, value := range values {
		if strings.TrimSpace(value) == target {
			return true
		}
	}
	return false
}

func validateTableSchema(schema TableSchema) error {
	required := map[string]bool{"seq": false, "region": false, "project": false, "partner": false}
	headers := map[string]bool{}
	for _, column := range schema.Columns {
		key := strings.TrimSpace(column.Key)
		header := strings.TrimSpace(column.Header)
		if key == "" || header == "" {
			return fmt.Errorf("OCR table columns require key and header")
		}
		if _, ok := required[key]; !ok {
			return fmt.Errorf("unsupported OCR table column %q", key)
		}
		if required[key] {
			return fmt.Errorf("duplicate OCR table column %q", key)
		}
		if headers[header] {
			return fmt.Errorf("duplicate OCR table header %q", header)
		}
		required[key] = true
		headers[header] = true
	}
	for key, found := range required {
		if !found {
			return fmt.Errorf("OCR table schema missing %s column", key)
		}
	}
	return nil
}

// ExtractTable converts OCR observations into strict table rows. Required
// headers must be visible, every data line must have a numeric sequence, and
// every required cell must be present. Extra header columns fail closed.
func ExtractTable(document OCRDocument, schema TableSchema, expectedRows int, minimumConfidence float64) ([]OCRFieldRow, error) {
	if strings.TrimSpace(document.Engine) == "" {
		return nil, workflowError(CodeOCRFailClosed, "OCR engine name is missing")
	}
	if len(document.UnknownFields) > 0 {
		return nil, workflowError(CodeOCRFailClosed, "OCR reported unknown fields", document.UnknownFields...)
	}
	if err := validateTableSchema(schema); err != nil {
		return nil, workflowError(CodeOCRFailClosed, "invalid OCR table schema", err.Error())
	}
	if expectedRows <= 0 {
		return nil, workflowError(CodeOCRFailClosed, "expected row count must be positive")
	}
	if len(document.Observations) == 0 {
		return nil, workflowError(CodeOCRFailClosed, "OCR returned no observations")
	}
	for index, observation := range document.Observations {
		if err := validateObservation(observation); err != nil {
			return nil, workflowError(CodeOCRFailClosed, "invalid OCR observation", fmt.Sprintf("observation[%d]: %v", index, err))
		}
	}

	headers := make([]OCRObservation, 0, len(schema.Columns))
	headerByText := map[string]TableColumn{}
	for _, column := range schema.Columns {
		headerByText[column.Header] = column
	}
	for _, observation := range document.Observations {
		if _, ok := headerByText[strings.TrimSpace(observation.Text)]; ok {
			headers = append(headers, observation)
		}
	}
	if len(headers) != len(schema.Columns) {
		return nil, workflowError(CodeOCRFailClosed, "OCR table header incomplete", fmt.Sprintf(
			"found=%d required=%d", len(headers), len(schema.Columns),
		))
	}
	tolerance := averageHeight(headers) * 0.75
	if tolerance < 0.008 {
		tolerance = 0.008
	}
	headerY := averageY(headers)
	for _, header := range headers {
		if math.Abs(header.Y-headerY) > tolerance {
			return nil, workflowError(CodeOCRFailClosed, "OCR table headers are not on one row")
		}
	}
	for _, observation := range document.Observations {
		if math.Abs(observation.Y-headerY) <= tolerance {
			if _, ok := headerByText[strings.TrimSpace(observation.Text)]; !ok {
				return nil, workflowError(CodeOCRFailClosed, "OCR table has an unsupported header", observation.Text)
			}
		}
	}
	sort.Slice(headers, func(a, b int) bool { return observationCenter(headers[a]) < observationCenter(headers[b]) })
	columnByKey := map[string]int{}
	for _, column := range schema.Columns {
		for headerIndex, header := range headers {
			if strings.TrimSpace(header.Text) == column.Header {
				columnByKey[column.Key] = headerIndex
				break
			}
		}
	}

	type rowGroup struct {
		y            float64
		observations []OCRObservation
	}
	var groups []rowGroup
	for _, observation := range document.Observations {
		if observation.Y >= headerY-tolerance {
			continue
		}
		placed := false
		for index := range groups {
			if math.Abs(groups[index].y-observation.Y) <= tolerance {
				groups[index].observations = append(groups[index].observations, observation)
				groups[index].y = (groups[index].y*float64(len(groups[index].observations)-1) + observation.Y) / float64(len(groups[index].observations))
				placed = true
				break
			}
		}
		if !placed {
			groups = append(groups, rowGroup{y: observation.Y, observations: []OCRObservation{observation}})
		}
	}
	sort.Slice(groups, func(a, b int) bool { return groups[a].y > groups[b].y })

	var rows []OCRFieldRow
	seen := map[int]bool{}
	for groupIndex, group := range groups {
		cellTexts := make([][]string, len(headers))
		cellConfidence := make([]float64, len(headers))
		cellRaw := make([][]string, len(headers))
		for columnIndex := range cellConfidence {
			cellConfidence[columnIndex] = 1
		}
		for _, observation := range group.observations {
			columnIndex := nearestColumn(observationCenter(observation), headers)
			cellTexts[columnIndex] = append(cellTexts[columnIndex], strings.TrimSpace(observation.Text))
			cellRaw[columnIndex] = append(cellRaw[columnIndex], strings.TrimSpace(observation.Text))
			if observation.Confidence < cellConfidence[columnIndex] {
				cellConfidence[columnIndex] = observation.Confidence
			}
		}
		seqText := strings.Join(cellTexts[columnByKey["seq"]], "")
		seq, err := strconv.Atoi(seqText)
		if err != nil || seq <= 0 {
			return nil, workflowError(CodeOCRFailClosed, "OCR data row has an invalid sequence", fmt.Sprintf(
				"row=%d seq_text=%q", groupIndex+1, seqText,
			))
		}
		row := OCRFieldRow{
			Seq:        seq,
			Region:     strings.Join(cellTexts[columnByKey["region"]], " "),
			Project:    strings.Join(cellTexts[columnByKey["project"]], " "),
			Partner:    strings.Join(cellTexts[columnByKey["partner"]], " "),
			Confidence: tableMinimumConfidence(cellConfidence...),
			RawText:    strings.Join(flattenStrings(cellRaw), " "),
		}
		if row.Region == "" || row.Project == "" || row.Partner == "" {
			return nil, workflowError(CodeOCRFailClosed, "OCR data row is incomplete", fmt.Sprintf("seq=%d", row.Seq))
		}
		if row.Confidence < minimumConfidence {
			return nil, workflowError(CodeOCRFailClosed, "OCR data row confidence is below threshold", fmt.Sprintf(
				"seq=%d confidence=%.4f required=%.4f", row.Seq, row.Confidence, minimumConfidence,
			))
		}
		if seen[row.Seq] {
			return nil, workflowError(CodeOCRFailClosed, "duplicate OCR sequence", strconv.Itoa(row.Seq))
		}
		seen[row.Seq] = true
		rows = append(rows, row)
	}
	if len(rows) != expectedRows {
		return nil, workflowError(CodeOCRFailClosed, "OCR row count mismatch", fmt.Sprintf(
			"found=%d expected=%d", len(rows), expectedRows,
		))
	}
	for seq := 1; seq <= expectedRows; seq++ {
		if !seen[seq] {
			return nil, workflowError(CodeOCRFailClosed, "missing OCR sequence", strconv.Itoa(seq))
		}
	}
	sort.Slice(rows, func(a, b int) bool { return rows[a].Seq < rows[b].Seq })
	return rows, nil
}

func validateObservation(observation OCRObservation) error {
	if strings.TrimSpace(observation.Text) == "" {
		return fmt.Errorf("text is empty")
	}
	if math.IsNaN(observation.Confidence) || observation.Confidence < 0 || observation.Confidence > 1 {
		return fmt.Errorf("confidence %.4f is invalid", observation.Confidence)
	}
	for name, value := range map[string]float64{
		"x": observation.X, "y": observation.Y, "width": observation.Width, "height": observation.Height,
	} {
		if math.IsNaN(value) || value < 0 || value > 1 {
			return fmt.Errorf("%s %.4f is outside 0..1", name, value)
		}
	}
	if observation.X+observation.Width > 1.001 || observation.Y+observation.Height > 1.001 {
		return fmt.Errorf("observation box extends outside 0..1")
	}
	return nil
}

func averageHeight(observations []OCRObservation) float64 {
	total := 0.0
	for _, observation := range observations {
		total += observation.Height
	}
	return total / float64(len(observations))
}

func averageY(observations []OCRObservation) float64 {
	total := 0.0
	for _, observation := range observations {
		total += observation.Y
	}
	return total / float64(len(observations))
}

func observationCenter(observation OCRObservation) float64 {
	return observation.X + observation.Width/2
}

func nearestColumn(center float64, headers []OCRObservation) int {
	best := 0
	bestDistance := math.Abs(center - observationCenter(headers[0]))
	for index := 1; index < len(headers); index++ {
		distance := math.Abs(center - observationCenter(headers[index]))
		if distance < bestDistance {
			best = index
			bestDistance = distance
		}
	}
	return best
}

func tableMinimumConfidence(values ...float64) float64 {
	minimum := 1.0
	for _, value := range values {
		if value < minimum {
			minimum = value
		}
	}
	return minimum
}

func flattenStrings(values [][]string) []string {
	var out []string
	for _, group := range values {
		for _, value := range group {
			if strings.TrimSpace(value) != "" {
				out = append(out, value)
			}
		}
	}
	return out
}

// ParseDingTalkPrivateEvent converts the authorized bridge's raw DingTalk
// callback payload into the narrow ingress event. It accepts only one-to-one
// conversationType=1 payloads.
func ParseDingTalkPrivateEvent(raw []byte, receivedAt time.Time) (PrivateMessageEvent, error) {
	type textPayload struct {
		Content string `json:"content"`
	}
	type rawEvent struct {
		MsgType          string          `json:"msgtype"`
		MsgID            string          `json:"msgId"`
		ConversationID   string          `json:"conversationId"`
		ConversationType string          `json:"conversationType"`
		SenderStaffID    string          `json:"senderStaffId"`
		SenderID         string          `json:"senderId"`
		SenderNick       string          `json:"senderNick"`
		SenderName       string          `json:"senderName"`
		Text             textPayload     `json:"text"`
		Content          json.RawMessage `json:"content"`
		RobotCode        string          `json:"robotCode"`
		CreateAt         int64           `json:"createAt"`
	}
	var event rawEvent
	if err := decodeStrictJSON(raw, &event); err != nil {
		return PrivateMessageEvent{}, fmt.Errorf("decode DingTalk private event: %w", err)
	}
	senderID := strings.TrimSpace(event.SenderStaffID)
	if senderID == "" {
		senderID = strings.TrimSpace(event.SenderID)
	}
	senderName := strings.TrimSpace(event.SenderNick)
	if senderName == "" {
		senderName = strings.TrimSpace(event.SenderName)
	}
	result := PrivateMessageEvent{
		EventID:        strings.TrimSpace(event.MsgID),
		Provider:       "dingtalk-stream",
		ConversationID: strings.TrimSpace(event.ConversationID),
		Private:        strings.TrimSpace(event.ConversationType) == "1",
		SenderID:       senderID,
		SenderName:     senderName,
		MessageID:      strings.TrimSpace(event.MsgID),
		MessageType:    strings.ToLower(strings.TrimSpace(event.MsgType)),
		Text:           strings.TrimSpace(event.Text.Content),
		RobotCode:      strings.TrimSpace(event.RobotCode),
		ReceivedAt:     receivedAt,
	}
	if event.CreateAt > 0 {
		result.ReceivedAt = time.UnixMilli(event.CreateAt).UTC()
	}
	if result.MessageType == "picture" {
		content, err := parseDingTalkPictureContent(event.Content)
		if err != nil {
			return PrivateMessageEvent{}, err
		}
		result.PictureDownloadCode = content.DownloadCode
		if result.PictureDownloadCode == "" {
			result.PictureDownloadCode = content.PictureDownloadCode
		}
		if result.PictureDownloadCode == "" {
			return PrivateMessageEvent{}, workflowError(CodeInvalidInput, "DingTalk picture event has no download code")
		}
	}
	return result, nil
}

func parseDingTalkPictureContent(raw json.RawMessage) (struct {
	DownloadCode        string `json:"downloadCode"`
	PictureDownloadCode string `json:"pictureDownloadCode"`
}, error) {
	var content struct {
		DownloadCode        string `json:"downloadCode"`
		PictureDownloadCode string `json:"pictureDownloadCode"`
	}
	if len(raw) == 0 || string(raw) == "null" {
		return content, workflowError(CodeInvalidInput, "DingTalk picture event has no content")
	}
	if raw[0] == '"' {
		var encoded string
		if err := json.Unmarshal(raw, &encoded); err != nil {
			return content, fmt.Errorf("decode DingTalk picture content string: %w", err)
		}
		raw = []byte(encoded)
	}
	if err := json.Unmarshal(raw, &content); err != nil {
		return content, fmt.Errorf("decode DingTalk picture content: %w", err)
	}
	content.DownloadCode = strings.TrimSpace(content.DownloadCode)
	content.PictureDownloadCode = strings.TrimSpace(content.PictureDownloadCode)
	if content.DownloadCode == "" && content.PictureDownloadCode == "" {
		return content, workflowError(CodeInvalidInput, "DingTalk picture event has no download code")
	}
	return content, nil
}

// CopyLocalImage is used by the CLI's explicit --image test/manual path. It
// copies the source into the private image directory and records its hash.
func CopyLocalImage(path, imageDir string, maxBytes int64) (DownloadedImage, error) {
	return copyImageFile(path, imageDir, maxBytes)
}

func privateImageFile(imageDir, sha string, contentType string) (string, error) {
	if err := os.MkdirAll(imageDir, 0o700); err != nil {
		return "", fmt.Errorf("create image directory: %w", err)
	}
	extension := ".bin"
	switch contentType {
	case "image/png":
		extension = ".png"
	case "image/jpeg":
		extension = ".jpg"
	case "image/webp":
		extension = ".webp"
	case "image/gif":
		extension = ".gif"
	}
	return filepath.Join(imageDir, sha+extension), nil
}
