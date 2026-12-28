package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Allow trip attachments up to 25 MB (matching signed MCP uploads) and store an
// optional short note on each attachment.
func init() {
	const (
		oldMaxSize = 5 * 1024 * 1024
		newMaxSize = 25 * 1024 * 1024
	)

	m.Register(func(app core.App) error {
		attachments, err := app.FindCollectionByNameOrId("trip_attachments")
		if err != nil {
			return err
		}
		if fileField, ok := attachments.Fields.GetByName("file").(*core.FileField); ok {
			fileField.MaxSize = newMaxSize
		}
		if attachments.Fields.GetByName("note") == nil {
			attachments.Fields.Add(&core.TextField{
				Name: "note",
				Max:  1000,
			})
		}
		return app.Save(attachments)
	}, func(app core.App) error {
		attachments, err := app.FindCollectionByNameOrId("trip_attachments")
		if err != nil {
			return err
		}
		if fileField, ok := attachments.Fields.GetByName("file").(*core.FileField); ok {
			fileField.MaxSize = oldMaxSize
		}
		attachments.Fields.RemoveByName("note")
		return app.Save(attachments)
	})
}
