package redfish

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"sync"
	"sync/atomic"
)

type FirmwareCollection struct {
	Members []ODataRef `json:"Members"`
}

type FirmwareComponent struct {
	ID         string `json:"Id"`
	Name       string `json:"Name"`
	Version    string `json:"Version"`
	Updateable bool   `json:"Updateable"`
	Status     Status `json:"Status"`
	// SoftwareId is Dell's stable per-device identifier (e.g. "159" for BIOS,
	// "25227" for a NIC). It matches <SupportedDevices><Device componentID="...">
	// in the catalog SoftwareComponent. This is THE field Dell's own DRM uses
	// for catalog comparison — display names and component types are unreliable.
	SoftwareId string `json:"SoftwareId"`
}

func (c *Client) GetFirmwareInventory() ([]FirmwareComponent, error) {
	var col FirmwareCollection
	if err := c.get("/UpdateService/FirmwareInventory", &col); err != nil {
		return nil, err
	}

	// Fetch all components in parallel — serial fetches with 50+ components
	// can block the initial poll for several minutes.
	const maxConcurrent = 10
	sem := make(chan struct{}, maxConcurrent)
	components := make([]FirmwareComponent, len(col.Members))
	var wg sync.WaitGroup
	for i, ref := range col.Members {
		wg.Add(1)
		go func(i int, path string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var comp FirmwareComponent
			if err := c.get(path, &comp); err != nil || comp.ID == "" {
				id := resourceID(path)
				comp = FirmwareComponent{ID: id, Name: id, Status: Status{Health: "Unreadable"}}
			}
			components[i] = comp
		}(i, stripBaseURL(ref.ID))
	}
	wg.Wait()

	if err := c.requestContext().Err(); err != nil {
		return nil, err
	}
	return normalizeFirmwareInventory(components), nil
}

// normalizeFirmwareInventory removes iDRAC rollback history and collapses
// equivalent Current/Installed records for the same physical component. Dell
// exposes Previous-* entries through FirmwareInventory, but they are not the
// running firmware and must never participate in update comparisons.
//
// A record is collapsed only when SoftwareId, name, version, and the iDRAC
// target after "__" are identical. This preserves separate ports and exposes
// inconsistent Current/Installed versions instead of hiding them.
func normalizeFirmwareInventory(components []FirmwareComponent) []FirmwareComponent {
	result := make([]FirmwareComponent, 0, len(components))
	seen := make(map[string]int, len(components))

	for _, comp := range components {
		state, target := firmwareInventoryIdentity(comp.ID)
		if state == "previous" {
			continue
		}

		key := ""
		if target != "" && (state == "current" || state == "installed") {
			key = strings.Join([]string{
				strings.TrimSpace(comp.SoftwareId),
				strings.TrimSpace(comp.Name),
				strings.TrimSpace(comp.Version),
				target,
			}, "\x00")
		}
		if index, ok := seen[key]; key != "" && ok {
			// Installed is the canonical running record when iDRAC returns the
			// same component as both Current and Installed.
			if state == "installed" {
				result[index] = comp
			}
			continue
		}
		if key != "" {
			seen[key] = len(result)
		}
		result = append(result, comp)
	}

	return result
}

func firmwareInventoryIdentity(id string) (state, target string) {
	state, _, ok := strings.Cut(strings.TrimSpace(id), "-")
	if !ok {
		return "", ""
	}
	_, target, ok = strings.Cut(id, "__")
	if !ok || strings.TrimSpace(target) == "" {
		target = ""
	}
	return strings.ToLower(state), strings.ToLower(strings.TrimSpace(target))
}

type UpdateParams struct {
	Targets                   []string `json:"Targets"`
	RedfishOperationApplyTime string   `json:"@Redfish.OperationApplyTime"`
}

// ErrFirmwareUploadUnknown means the request may have staged the update even
// though there is no usable iDRAC job reference.
var ErrFirmwareUploadUnknown = errors.New("firmware upload outcome unknown")

// UploadFirmware uploads a DUP file and returns the iDRAC job ID from the
// Location header. It streams the package and still sends Content-Length,
// which avoids holding a second full firmware image in a small LXC appliance.
func (c *Client) UploadFirmware(filename string, fileData io.Reader, fileSize int64, applyTime string) (string, error) {
	if applyTime == "" {
		applyTime = "OnReset"
	}
	if applyTime != "OnReset" {
		return "", fmt.Errorf("only OnReset firmware apply is allowed")
	}
	if fileSize < 0 {
		return "", fmt.Errorf("firmware package size must not be negative")
	}
	params := UpdateParams{
		Targets:                   []string{},
		RedfishOperationApplyTime: applyTime,
	}
	paramsJSON, _ := json.Marshal(params)

	var prefix bytes.Buffer
	writer := multipart.NewWriter(&prefix)

	// UpdateParameters part
	ph := make(textproto.MIMEHeader)
	ph.Set("Content-Disposition", `form-data; name="UpdateParameters"`)
	ph.Set("Content-Type", "application/json")
	part, err := writer.CreatePart(ph)
	if err != nil {
		return "", err
	}
	part.Write(paramsJSON)

	// UpdateFile part
	fh := make(textproto.MIMEHeader)
	fh.Set("Content-Disposition", fmt.Sprintf(`form-data; name="UpdateFile"; filename="%s"`, filename))
	fh.Set("Content-Type", "application/octet-stream")
	_, err = writer.CreatePart(fh)
	if err != nil {
		return "", err
	}
	contentType := writer.FormDataContentType()
	suffix := "\r\n--" + writer.Boundary() + "--\r\n"
	body := io.MultiReader(&prefix, fileData, strings.NewReader(suffix))
	contentLength := int64(prefix.Len()) + fileSize + int64(len(suffix))

	var sent atomic.Bool
	ctx := httptrace.WithClientTrace(c.requestContext(), &httptrace.ClientTrace{
		WroteHeaders: func() { sent.Store(true) },
	})
	req, err := c.newPOST(ctx, "/UpdateService/MultipartUpload", body, contentType, contentLength)
	if err != nil {
		return "", err
	}
	resp, err := c.uploadClient.Do(req)
	if err != nil {
		if sent.Load() {
			return "", fmt.Errorf("%w: %w", ErrFirmwareUploadUnknown, err)
		}
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		// Only a definitive client rejection is safe to release. A proxy
		// timeout or server error can follow successful staging.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout {
			return "", fmt.Errorf("upload rejected (%d): %s", resp.StatusCode, string(b))
		}
		return "", fmt.Errorf("%w: upload returned HTTP %d", ErrFirmwareUploadUnknown, resp.StatusCode)
	}

	location := resp.Header.Get("Location")
	if _, err := jobPathFromLocation(location); err != nil || len(resp.Header.Values("Location")) != 1 {
		return "", fmt.Errorf("%w: missing or invalid firmware job location", ErrFirmwareUploadUnknown)
	}
	// Extract job ID from e.g. /redfish/v1/TaskService/Tasks/JID_xxx
	return location, nil
}
