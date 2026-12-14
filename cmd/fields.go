package cmd

import (
	"encoding/json"
	"time"
)

// recordFields are the parts of an audit log record that are indexed in the
// database. Kubernetes details live in JSON strings nested in the message string,
// so they are decoded once here.
type recordFields struct {
	UUID        string
	Time        time.Time
	Category    string
	Tenant      string
	Username    string
	Namespace   string
	Verb        string // object.type: create, patch, update, delete, data read event, ...
	Resource    string // objectRef.Resource: configmaps, serviceaccounts, ...
	Subresource string // objectRef.Subresource: token, status, ...
	ObjectName  string // objectRef.Name
	RequestURI  string
	Status      string // responseStatus: 200, 201, 409, ...
}

// extractFields decodes the indexed fields of a raw API record.
func extractFields(raw json.RawMessage) (recordFields, error) {
	var rec struct {
		MessageUUID string `json:"message_uuid"`
		Time        string `json:"time"`
		Tenant      string `json:"tenant"`
		User        string `json:"user"`
		Category    string `json:"category"`
		Message     string `json:"message"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return recordFields{}, err
	}
	f := recordFields{
		UUID:     rec.MessageUUID,
		Category: rec.Category,
		Tenant:   rec.Tenant,
		Username: recordUsername(rec.User),
	}
	if t, err := time.Parse(time.RFC3339Nano, rec.Time); err == nil {
		f.Time = t.UTC()
	} else {
		return f, err
	}
	m := parseMessage(rec.Message)
	f.Namespace, f.Verb, f.Resource, f.Subresource = m.namespace, m.verb, m.resource, m.subresource
	f.ObjectName, f.RequestURI, f.Status = m.name, m.requestURI, m.status
	return f, nil
}

// recordUsername returns the username of the record's user field, which is either
// a JSON object ({"username": ...}) or a plain string.
func recordUsername(user string) string {
	var u struct {
		Username string `json:"username"`
	}
	if json.Unmarshal([]byte(user), &u) == nil && u.Username != "" {
		return u.Username
	}
	return user
}

type messageInfo struct {
	namespace, verb, resource, subresource, name, requestURI, status string
}

// parseMessage extracts the Kubernetes details from a record's message field.
// Messages that aren't Kubernetes calls (security events, data access) yield
// only the verb, if any.
func parseMessage(message string) messageInfo {
	var msg struct {
		Object struct {
			Type string          `json:"type"`
			ID   json.RawMessage `json:"id"`
		} `json:"object"`
	}
	if json.Unmarshal([]byte(message), &msg) != nil {
		return messageInfo{}
	}
	info := messageInfo{verb: msg.Object.Type}
	var id struct {
		ObjectRef      string `json:"objectRef"`
		RequestURI     string `json:"requestURI"`
		ResponseStatus string `json:"responseStatus"`
	}
	if json.Unmarshal(msg.Object.ID, &id) != nil {
		return info
	}
	info.requestURI, info.status = id.RequestURI, id.ResponseStatus
	if id.ObjectRef != "" {
		var ref struct {
			Resource, Subresource, Namespace, Name string
		}
		if json.Unmarshal([]byte(id.ObjectRef), &ref) == nil {
			info.namespace, info.resource, info.subresource, info.name = ref.Namespace, ref.Resource, ref.Subresource, ref.Name
		}
	}
	if info.namespace == "" {
		if m := namespaceInURI.FindStringSubmatch(id.RequestURI); m != nil {
			info.namespace = m[1]
		}
	}
	return info
}
