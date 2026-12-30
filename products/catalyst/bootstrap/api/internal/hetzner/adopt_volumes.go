package hetzner

// The storage driver names its disks by the claim (`pvc-<uid>`) and gives them
// no label of the Sovereign, so neither pass of Purge finds them. What tells
// whose disk it is, is the server it is attached to, and that is lost with the
// server. So a wipe labels them before its destroy: from then on the label
// sweep of Purge deletes them, the verification reads them, and a retried wipe
// still knows them.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
)

// LabelAttachedVolumes gives the Sovereign's label to every disk attached to
// one of the Sovereign's own servers. A disk's other labels stay, a disk with
// the label of another Sovereign is not changed but named, and a disk attached
// to no server is not touched: nothing tells whose it is. One disk that failed
// does not stop the others.
func LabelAttachedVolumes(ctx context.Context, token, sovereignFQDN string, progress func(string)) error {
	if err := validateSovereignFQDNForPurge(sovereignFQDN); err != nil {
		return err
	}
	if progress == nil {
		progress = func(string) {}
	}
	servers, err := listResources(ctx, token, "/v1/servers", FilterByLabel(PurgeLabelKey, sovereignFQDN), "servers")
	if err != nil {
		return fmt.Errorf("list servers: %w", err)
	}
	if len(servers) == 0 {
		return nil
	}
	own := make(map[int64]bool, len(servers))
	for _, s := range servers {
		own[s.ID] = true
	}
	volumes, err := listAllResources(ctx, token, "/v1/volumes", "volumes")
	if err != nil {
		return fmt.Errorf("list volumes: %w", err)
	}
	var failed []error
	labelled := 0
	for _, v := range volumes {
		if v.Server == nil || !own[*v.Server] {
			continue
		}
		switch v.Labels[PurgeLabelKey] {
		case sovereignFQDN:
			continue
		case "":
		default:
			failed = append(failed, fmt.Errorf("volume %s is attached to a server of this Sovereign and carries the label of another one: not changed", v.Name))
			continue
		}
		if err := labelVolume(ctx, token, v, sovereignFQDN); err != nil {
			failed = append(failed, fmt.Errorf("label volume %s: %w", v.Name, err))
			continue
		}
		labelled++
	}
	if labelled > 0 {
		progress(fmt.Sprintf("%d disks of the storage driver labelled for the wipe", labelled))
	}
	return errors.Join(failed...)
}

// labelVolume writes the disk's labels with the Sovereign's one added: the API
// replaces the whole set, so the ones it has are sent back.
func labelVolume(ctx context.Context, token string, v hetznerResource, sovereignFQDN string) error {
	labels := map[string]string{PurgeLabelKey: sovereignFQDN}
	for k, val := range v.Labels {
		if k != PurgeLabelKey {
			labels[k] = val
		}
	}
	body, err := json.Marshal(map[string]any{"labels": labels})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		"https://api.hetzner.cloud/v1/volumes/"+strconv.FormatInt(v.ID, 10), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := purgeHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}
