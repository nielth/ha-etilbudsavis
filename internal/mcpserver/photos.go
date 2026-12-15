package mcpserver

// Photos of the calorie-tracked recipes. claude.ai cannot pass on a picture
// the user sends in the chat, so a photo comes from a link, a recipe
// website's recipe, or the upload page in the web UI.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"kjokkenhjelp/internal/meny"
	"kjokkenhjelp/internal/photo"
	"kjokkenhjelp/internal/store"
)

type photoIn struct {
	trackedRef
	ImageURL  string `json:"image_url,omitempty" jsonschema:"a link to a picture (JPEG or PNG)"`
	WebRecipe string `json:"from_web_recipe,omitempty" jsonschema:"use the picture of this recipe-website recipe (url or name)"`
	Remove    bool   `json:"remove,omitempty" jsonschema:"remove the recipe's photo"`
}

type trackedListIn struct {
	Images bool `json:"images,omitempty" jsonschema:"also return the recipes' photos (up to 6), only when the user asks to see them"`
}

type trackedGetIn struct {
	trackedRef
	Image bool `json:"image,omitempty" jsonschema:"also return the recipe's photo, only when the user asks to see it"`
}

func (h *handlers) registerPhotos(s *mcp.Server) {
	add(s, "set_tracked_recipe_photo", "Give a calorie-tracked recipe a photo: from a link (image_url) or a recipe-website recipe's picture (from_web_recipe), or remove it. A photo the user takes is uploaded on the web page in upload_page (a picture sent in the chat cannot be passed on).", false, h.setPhoto)
}

// photoPage is the web page where the user uploads a recipe's photo.
func (h *handlers) photoPage(id int) string {
	base := strings.TrimRight(h.a.Cfg.HTTP.PublicURL, "/")
	if base == "" {
		return fmt.Sprintf("/tracked#r%d on the Kjøkkenhjelp web page (home network)", id)
	}
	return fmt.Sprintf("%s/tracked#r%d", base, id)
}

// savePhoto downloads, shrinks and stores a recipe's photo.
func (h *handlers) savePhoto(ctx context.Context, recipeID int, url string) error {
	b, _, err := fetchImage(ctx, url, photo.MaxInput)
	if err != nil {
		return err
	}
	jpg, err := photo.Shrink(b)
	if err != nil {
		return err
	}
	return h.a.Store.SaveRecipePhoto(ctx, recipeID, jpg, url, time.Now())
}

func (h *handlers) setPhoto(ctx context.Context, in photoIn) (any, error) {
	r, err := h.a.Meny.Recipe(ctx, in.Recipe)
	if err != nil {
		return nil, err
	}
	res := map[string]any{"recipe": r.Name, "upload_page": h.photoPage(r.ID)}
	switch {
	case in.Remove:
		if err := h.a.Store.DeleteRecipePhoto(ctx, r.ID); err != nil {
			return nil, err
		}
		res["photo"] = "removed"
		return res, nil
	case in.WebRecipe != "":
		wr, err := h.a.Store.GetWebRecipe(ctx, in.WebRecipe)
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("no web recipe %q; use search_web_recipes", in.WebRecipe)
		}
		if err != nil {
			return nil, err
		}
		if wr.Image == "" {
			return nil, fmt.Errorf("%s has no picture", wr.Name)
		}
		in.ImageURL = wr.Image
	case in.ImageURL == "":
		res["photo"] = "none given: the user can upload one on upload_page"
		return res, nil
	}
	if err := h.savePhoto(ctx, r.ID, in.ImageURL); err != nil {
		return nil, fmt.Errorf("photo: %w", err)
	}
	res["photo"] = "saved"
	return res, nil
}

// withPhotos adds has_photo and upload_page to recipe views, and the
// photos themselves when asked (up to maxPictures).
func (h *handlers) withPhotos(ctx context.Context, views []map[string]any, ids []int, images bool) ([]mcp.Content, error) {
	have, err := h.a.Store.RecipePhotoIDs(ctx)
	if err != nil {
		return nil, err
	}
	var pics []mcp.Content
	for i, id := range ids {
		views[i]["has_photo"] = have[id]
		if !have[id] {
			views[i]["upload_page"] = h.photoPage(id)
			continue
		}
		if images && len(pics) < maxPictures {
			b, err := h.a.Store.RecipePhoto(ctx, id)
			if err != nil {
				return nil, err
			}
			pics = append(pics, &mcp.ImageContent{Data: b, MIMEType: "image/jpeg"})
		}
	}
	return pics, nil
}

// deleteTracked deletes a recipe and its photo.
func (h *handlers) deleteTracked(ctx context.Context, r meny.Recipe) error {
	if err := h.a.Meny.DeleteRecipe(ctx, r.ID); err != nil {
		return err
	}
	if err := h.a.Store.DeleteRecipePhoto(ctx, r.ID); err != nil {
		return errors.New("recipe deleted, but not its photo: " + err.Error())
	}
	return nil
}
