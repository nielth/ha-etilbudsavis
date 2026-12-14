package ha

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/pantry"
	"ha-etilbudsavis/internal/store"
)

// TodoSync mirrors the shopping list to an HA to-do entity, both ways:
//
//   - items on our list appear in HA with quantity and best deal;
//   - ticking an item in HA marks it bought (and adds it to stock);
//   - items typed into the HA list are imported ("Melk 2 l");
//   - items removed in HA are removed here.
type TodoSync struct {
	REST              *REST
	Entity            string
	Pantry            *pantry.Service
	CheckoffAddsStock bool
	Log               *slog.Logger
	mu                sync.Mutex
	// noDesc is set when the list cannot hold descriptions (HA's built-in
	// Shopping list): notes are then left out instead of failing.
	noDesc bool
}

func (t *TodoSync) desc(note string) string {
	if t.noDesc {
		return ""
	}
	return note
}

// noDescription reports HA's error for lists without descriptions.
func noDescription(err error) bool {
	return err != nil && strings.Contains(err.Error(), "does not support setting field: description")
}

func (t *TodoSync) update(ctx context.Context, uid, summary, note string) error {
	err := t.REST.TodoUpdate(ctx, t.Entity, uid, summary, "", t.desc(note))
	if noDescription(err) {
		t.noDesc = true
		t.Log.Info("to-do list has no descriptions; notes are left out", "entity", t.Entity)
		err = t.REST.TodoUpdate(ctx, t.Entity, uid, summary, "", "")
	}
	return err
}

func (t *TodoSync) add(ctx context.Context, summary, note string) error {
	err := t.REST.TodoAdd(ctx, t.Entity, summary, t.desc(note))
	if noDescription(err) {
		t.noDesc = true
		t.Log.Info("to-do list has no descriptions; notes are left out", "entity", t.Entity)
		err = t.REST.TodoAdd(ctx, t.Entity, summary, "")
	}
	return err
}

// Summary is how an item is shown in HA: "Kyllingfilet 2 kg".
func Summary(it store.ShoppingItem) string {
	if q := pantry.FormatQty(it.Quantity, it.Unit); q != "" {
		return it.Name + " " + q
	}
	return it.Name
}

var (
	qtySuffixRe = regexp.MustCompile(`^(.+?)\s+(\d+(?:[.,]\d+)?)\s*([a-zA-ZæøåÆØÅ]*)\.?$`)
	qtyPrefixRe = regexp.MustCompile(`^(\d+(?:[.,]\d+)?)\s*([a-zA-ZæøåÆØÅ]*)\.?\s+(.+)$`)
	knownUnits  = map[string]bool{"g": true, "kg": true, "hg": true, "ml": true, "cl": true, "dl": true, "l": true,
		"stk": true, "pk": true, "boks": true, "pose": true, "flaske": true, "glass": true, "brett": true, "ss": true, "ts": true}
)

// ParseItem splits "Melk 2 l", "2 kg poteter" or "Egg 12" into parts.
func ParseItem(s string) (name string, qty float64, unit string) {
	s = strings.TrimSpace(s)
	try := func(n, q, u string) bool {
		nu := pantry.NormalizeUnit(u)
		if u != "" && !knownUnits[nu] {
			return false
		}
		v, err := strconv.ParseFloat(strings.ReplaceAll(q, ",", "."), 64)
		if err != nil || v <= 0 {
			return false
		}
		name, qty, unit = strings.TrimSpace(n), v, nu
		if u == "" {
			unit = "stk"
		}
		return true
	}
	if m := qtySuffixRe.FindStringSubmatch(s); m != nil && try(m[1], m[2], m[3]) {
		return
	}
	if m := qtyPrefixRe.FindStringSubmatch(s); m != nil && try(m[3], m[1], m[2]) {
		name = strings.ToUpper(name[:1]) + name[1:]
		return
	}
	return s, 0, ""
}

// Sync reconciles once.
func (t *TodoSync) Sync(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	haItems, err := t.REST.TodoItems(ctx, t.Entity)
	if err != nil {
		return err
	}
	ours, err := t.Pantry.Store.ShoppingItems(ctx, true, now)
	if err != nil {
		return err
	}
	byUID := map[string]TodoItem{}
	for _, h := range haItems {
		byUID[h.UID] = h
	}
	linked := map[string]bool{}
	var errs []error
	added := false

	for _, it := range ours {
		if it.HAUID == "" {
			continue
		}
		linked[it.HAUID] = true
		h, ok := byUID[it.HAUID]
		switch {
		case !ok && !it.Done:
			// Removed in HA.
			t.Log.Info("todo: removed in HA", "item", it.Name)
			if err := t.Pantry.Store.DeleteShoppingItem(ctx, it.ID); err != nil {
				errs = append(errs, err)
			}
		case !ok:
			// Done and cleared in HA: nothing to do.
		case h.Status == "completed" && !it.Done:
			t.Log.Info("todo: bought in HA", "item", it.Name)
			if _, err := t.Pantry.CheckOff(ctx, it.ID, t.CheckoffAddsStock); err != nil {
				errs = append(errs, err)
			}
		case h.Status == "needs_action" && it.Done:
			if err := t.REST.TodoUpdate(ctx, t.Entity, h.UID, "", "completed", ""); err != nil {
				errs = append(errs, err)
			}
		case h.Status == "needs_action" && it.Reason == "ha" && h.Summary != Summary(it):
			// The user edited an item they created in HA: take their text.
			name, qty, unit := ParseItem(h.Summary)
			it.Name, it.Quantity, it.Unit = name, qty, unit
			if err := t.Pantry.Store.SaveShoppingItem(ctx, &it, now); err != nil {
				errs = append(errs, err)
			}
		case h.Status == "needs_action" && (h.Summary != Summary(it) || h.Description != t.desc(it.Note)):
			if err := t.update(ctx, h.UID, Summary(it), it.Note); err != nil {
				errs = append(errs, err)
			}
		}
	}

	// Open items not in HA yet: link to an identical HA item or add.
	for _, it := range ours {
		if it.HAUID != "" || it.Done {
			continue
		}
		if h, ok := findBySummary(haItems, Summary(it), linked); ok {
			it.HAUID = h.UID
			linked[h.UID] = true
			if err := t.Pantry.Store.SaveShoppingItem(ctx, &it, now); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if err := t.add(ctx, Summary(it), it.Note); err != nil {
			errs = append(errs, err)
			continue
		}
		added = true
	}

	// HA items we do not know: typed in by the user.
	for _, h := range haItems {
		if linked[h.UID] || h.Status != "needs_action" {
			continue
		}
		if t.matchesPending(ours, h) {
			continue
		}
		name, qty, unit := ParseItem(h.Summary)
		it := store.ShoppingItem{Name: name, Quantity: qty, Unit: unit, Reason: "ha", Note: h.Description, HAUID: h.UID}
		if p, err := t.Pantry.Store.FindProduct(ctx, name); err == nil {
			it.ProductID, it.Name = p.ID, p.Name
		} else if !errors.Is(err, store.ErrNotFound) {
			errs = append(errs, err)
			continue
		}
		t.Log.Info("todo: imported from HA", "item", h.Summary)
		if err := t.Pantry.Store.SaveShoppingItem(ctx, &it, now); err != nil {
			errs = append(errs, err)
		}
		linked[h.UID] = true
	}

	if added {
		// Link the uids HA assigned to what we just added.
		if items, err := t.REST.TodoItems(ctx, t.Entity); err == nil {
			ours, _ = t.Pantry.Store.ShoppingItems(ctx, false, now)
			for _, it := range ours {
				if it.HAUID != "" {
					continue
				}
				if h, ok := findBySummary(items, Summary(it), linked); ok {
					it.HAUID = h.UID
					linked[h.UID] = true
					if err := t.Pantry.Store.SaveShoppingItem(ctx, &it, now); err != nil {
						errs = append(errs, err)
					}
				}
			}
		}
	}
	return errors.Join(errs...)
}

// matchesPending: an HA item equal to one of ours that is waiting for its
// uid (added this round).
func (t *TodoSync) matchesPending(ours []store.ShoppingItem, h TodoItem) bool {
	for _, it := range ours {
		if it.HAUID == "" && !it.Done && match.Normalize(Summary(it)) == match.Normalize(h.Summary) {
			return true
		}
	}
	return false
}

func findBySummary(items []TodoItem, summary string, linked map[string]bool) (TodoItem, bool) {
	want := match.Normalize(summary)
	for _, h := range items {
		if !linked[h.UID] && h.Status == "needs_action" && match.Normalize(h.Summary) == want {
			return h, true
		}
	}
	return TodoItem{}, false
}

// Remove deletes an item from HA (when deleted on our side).
func (t *TodoSync) Remove(ctx context.Context, uid string) error {
	if uid == "" {
		return nil
	}
	return t.REST.TodoRemove(ctx, t.Entity, uid)
}
