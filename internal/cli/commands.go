package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gochathub/gochathub-server/internal/app"
	"github.com/gochathub/gochathub-server/internal/httpapi"
	"github.com/gochathub/gochathub-server/internal/migrate"
	"github.com/gochathub/gochathub-server/internal/model"
	"github.com/gochathub/gochathub-server/internal/service"
	"github.com/gochathub/gochathub-server/internal/storage"
)

func serveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Run the API + WebSocket server",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if os.Getenv("MIGRATIONS_ON_SERVE") == "1" {
				if err := migrateUp(ctx, b); err != nil {
					return err
				}
			}
			svc, hub, bridge, err := app.Assemble(b.q, b.cfg, b.log)
			if err != nil {
				return err
			}
			if bridge != nil {
				go bridge.Run(ctx)
			}
			go svc.Digest.Run(ctx)
			api := httpapi.New(svc, hub, b.log, b.cfg)
			srv := &http.Server{
				Addr:              b.cfg.ListenAddr,
				Handler:           api,
				ReadHeaderTimeout: 10 * time.Second,
				IdleTimeout:       2 * time.Minute,
			}
			b.log.Info("listening", "addr", b.cfg.ListenAddr)
			errCh := make(chan error, 1)
			go func() { errCh <- srv.ListenAndServe() }()
			select {
			case err := <-errCh:
				return err
			case <-ctx.Done():
			}
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err = srv.Shutdown(shutdownCtx)
			svc.AdminUsers.Wait() // in-flight admin notice mail, before closeFn drops the pool
			return err
		},
	}
}

// assembleFor builds the service graph for CLI commands (same layer as HTTP).
// Push/storage failures degrade: CLI ops work without external infra.
func assembleFor(b *boot) (*service.App, error) {
	svc, _, _, err := app.Assemble(b.q, b.cfg, b.log)
	if err != nil {
		b.log.Warn("partial assembly; continuing without push/storage", "err", err)
		return minimalApp(b), nil
	}
	return svc, nil
}

// minimalApp wires services that need no external infra (CLI ops work
// without S3/ntfy); the service graph itself comes from app.WireServices.
func minimalApp(b *boot) *service.App {
	svc := service.App{Store: b.q, Storage: storage.Disabled{}}
	app.WireServices(&svc, b.log, b.cfg.SessionTTL)
	return &svc
}

func migrateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "migrate",
		Short: "Apply pending database migrations",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			if err := migrateUp(cmd.Context(), b); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "migrations applied")
			return nil
		},
	}
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Fprintln(cmd.OutOrStdout(), Version)
		},
	}
}

// --- user commands ---

func userCmd() *cobra.Command {
	c := &cobra.Command{Use: "user", Short: "Manage user accounts"}
	c.AddCommand(userCreate(), userList(), userPasswd(), user2FAReset(), userPasskeyList(), userPasskeyReset(), userEnable(), userDisable(), userDelete())
	return c
}

func user2FAReset() *cobra.Command {
	return &cobra.Command{
		Use: "2fa-reset <username>", Short: "Remove a user's two-factor auth (lost device; revokes sessions)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			app, err := assembleFor(b)
			if err != nil {
				return err
			}
			return app.Auth.ResetTOTP(cmd.Context(), args[0])
		},
	}
}

func userPasskeyList() *cobra.Command {
	return &cobra.Command{
		Use: "passkey-list <username>", Short: "List a user's passkeys", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			app, err := assembleFor(b)
			if err != nil {
				return err
			}
			vs, err := app.Auth.PasskeysForUsername(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			for _, v := range vs {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", v.ID, v.Name, v.CreatedAt.Format(time.RFC3339))
			}
			return nil
		},
	}
}

func userPasskeyReset() *cobra.Command {
	return &cobra.Command{
		Use: "passkey-reset <username>", Short: "Remove all of a user's passkeys (lost device; revokes sessions)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			app, err := assembleFor(b)
			if err != nil {
				return err
			}
			n, err := app.Auth.RemovePasskeys(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "removed %d passkey(s)\n", n)
			return nil
		},
	}
}

func userCreate() *cobra.Command {
	var email, displayName, role, pwFile string
	var yes bool
	cmd := &cobra.Command{
		Use:   "create <username>",
		Short: "Create a user account",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pw, err := readPassword(pwFile)
			if err != nil || pw == "" {
				return fmt.Errorf("password required via --password-stdin")
			}
			_ = yes
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			display := displayName
			if display == "" {
				display = args[0]
			}
			app, err := assembleFor(b)
			if err != nil {
				return err
			}
			row, err := app.Users.CreateUser(cmd.Context(), args[0], display, email, pw, role)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), row.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&email, "email", "", "optional email")
	cmd.Flags().StringVar(&displayName, "display-name", "", "display name (defaults to username)")
	cmd.Flags().StringVar(&role, "role", "user", "user|moderator|admin")
	cmd.Flags().StringVar(&pwFile, "password-stdin", "", "read password from file or '-' for stdin")
	return cmd
}

func userList() *cobra.Command {
	var asJSON bool
	return &cobra.Command{
		Use: "list", Short: "List users",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			rows, err := b.q.ListUsers(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(rows)
			}
			for _, u := range rows {
				state := "enabled"
				if !u.Enabled {
					state = "disabled"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\t%s\n", u.ID, u.Username, u.DisplayName, u.Role, state)
			}
			return nil
		},
	}
}

func userPasswd() *cobra.Command {
	var pwFile string
	cmd := &cobra.Command{
		Use: "passwd <username>", Short: "Reset a user's password (revokes sessions)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pw, err := readPassword(pwFile)
			if err != nil || pw == "" {
				return fmt.Errorf("password required via --password-stdin")
			}
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			app, err := assembleFor(b)
			if err != nil {
				return err
			}
			return app.Users.SetPassword(cmd.Context(), args[0], pw)
		},
	}
	cmd.Flags().StringVar(&pwFile, "password-stdin", "", "read password from file or '-' for stdin")
	return cmd
}

func userEnable() *cobra.Command {
	return &cobra.Command{
		Use: "enable <username>", Short: "Enable an account", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			app, err := assembleFor(b)
			if err != nil {
				return err
			}
			return app.Users.SetEnabled(cmd.Context(), args[0], true)
		},
	}
}

func userDisable() *cobra.Command {
	return &cobra.Command{
		Use: "disable <username>", Short: "Disable an account", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			app, err := assembleFor(b)
			if err != nil {
				return err
			}
			err = app.Users.SetEnabled(cmd.Context(), args[0], false)
			if errors.Is(err, service.ErrConflict) {
				return fmt.Errorf("refusing: %s is the last enabled admin; create another admin first", args[0])
			}
			return err
		},
	}
}

func userDelete() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use: "delete <username>", Short: "Delete a user permanently", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return fmt.Errorf("refusing to delete without --yes")
			}
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			app, err := assembleFor(b)
			if err != nil {
				return err
			}
			err = app.Users.DeleteUser(cmd.Context(), args[0])
			if errors.Is(err, service.ErrConflict) {
				return fmt.Errorf("cannot delete %s: last enabled admin, or the user has messages, rooms or webhooks (history is kept); use 'user disable' instead", args[0])
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "required confirmation")
	return cmd
}

// --- rocket.chat import ---

// rcmigrateCmd imports a Rocket.Chat mongodump archive (internal/migrate).
func rcmigrateCmd() *cobra.Command {
	var archivePath string
	var dryRun, skipFiles bool
	cmd := &cobra.Command{
		Use:          "rcmigrate --archive <backup.archive>",
		Short:        "Import a Rocket.Chat mongodump archive (repeatable; delta for re-runs)",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if archivePath == "" {
				return fmt.Errorf("--archive required")
			}
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			var stg *storage.S3
			if b.cfg.S3Endpoint != "" {
				stg, err = storage.NewS3(cmd.Context(), b.cfg.S3Endpoint, b.cfg.S3PublicEndpoint, b.cfg.S3Region, b.cfg.S3Bucket, b.cfg.S3AccessKey, b.cfg.S3SecretKey, b.cfg.S3UseTLS)
				if err != nil {
					return fmt.Errorf("s3: %w", err)
				}
			}
			sum, err := migrate.RcMigrate(cmd.Context(), b.q, stg, migrate.RcOpts{
				Archive: archivePath, DryRun: dryRun, SkipFiles: skipFiles, Log: b.log,
			})
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(sum)
		},
	}
	cmd.Flags().StringVar(&archivePath, "archive", "", "mongodump --archive file (raw BSON)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "map and report without writing")
	cmd.Flags().BoolVar(&skipFiles, "skip-files", false, "skip attachment/avatar upload to S3")
	return cmd
}

// readPassword reads from stdin (or a file for scripts); never logs.
func readPassword(from string) (string, error) {
	if from == "" || from == "-" {
		fmt.Fprint(os.Stderr, "password: ")
		return readLine(os.Stdin)
	}
	f, err := os.Open(from)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return readLine(f)
}

func readLine(f io.Reader) (string, error) {
	var b strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := f.Read(buf)
		if n == 1 {
			if buf[0] == '\n' || buf[0] == '\r' {
				break
			}
			b.WriteByte(buf[0])
		}
		if err != nil {
			break
		}
	}
	return b.String(), nil
}

// --- room commands ---

func roomCmd() *cobra.Command {
	c := &cobra.Command{Use: "room", Short: "Manage rooms"}
	c.AddCommand(roomCreate(), roomList(), roomArchive(), roomMembers(), roomInvite())
	return c
}

func roomCreate() *cobra.Command {
	var typ, description, actingUser string
	cmd := &cobra.Command{
		Use: "create <name>", Short: "Create a room as an acting user", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			app, err := assembleFor(b)
			if err != nil {
				return err
			}
			creator, err := b.q.UserByUsername(cmd.Context(), actingUser)
			if err != nil {
				return fmt.Errorf("acting user %q: %w", actingUser, err)
			}
			p := service.Principal{UserID: creator.ID, Role: creator.Role, Kind: "api_token"}
			var rt model.RoomType
			switch typ {
			case "public":
				rt = model.RoomPublic
			case "private":
				rt = model.RoomPrivate
			default:
				return fmt.Errorf("--type must be public|private")
			}
			room, err := app.Rooms.Create(cmd.Context(), p, service.CreateInput{
				Type: rt, Name: args[0], Description: description,
			})
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), room.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&typ, "type", "public", "public|private")
	cmd.Flags().StringVar(&description, "description", "", "room description")
	cmd.Flags().StringVar(&actingUser, "user", "", "acting username (room creator)")
	return cmd
}

func roomList() *cobra.Command {
	var asJSON bool
	return &cobra.Command{
		Use: "list", Short: "List all rooms",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			rows, err := b.q.ListAllRooms(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(rows)
			}
			for _, r := range rows {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\tarchived=%v\n", r.ID, r.Type, strValue(r.Name), r.ArchivedAt != nil)
			}
			return nil
		},
	}
}

func strValue(s *string) string {
	if s == nil {
		return "-"
	}
	return *s
}

func roomArchive() *cobra.Command {
	return &cobra.Command{
		Use: "archive <room-id>", Short: "Archive a room", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			if err := b.q.ArchiveRoom(cmd.Context(), args[0]); err != nil {
				return err
			}
			_ = b.q.Audit(cmd.Context(), "", "room.archive", "room", args[0], []byte(`{}`), nil)
			return nil
		},
	}
}

func roomMembers() *cobra.Command {
	return &cobra.Command{
		Use: "members <room-id>", Short: "List room members", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			rows, err := b.q.RoomMembers(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			for _, m := range rows {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", m.UserID, m.Role, m.Username)
			}
			return nil
		},
	}
}

func roomInvite() *cobra.Command {
	return &cobra.Command{
		Use: "invite <room-id> <username>", Short: "Add a member directly", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			invitee, err := b.q.UserByUsername(cmd.Context(), args[1])
			if err != nil {
				return fmt.Errorf("invitee %q: %w", args[1], err)
			}
			if err := b.q.AddMember(cmd.Context(), args[0], invitee.ID, "member"); err != nil {
				return err
			}
			_ = b.q.Audit(cmd.Context(), "", "room.add_member", "room", args[0], []byte(`{"user_id":"`+invitee.ID+`"}`), nil)
			return nil
		},
	}
}

// --- token commands ---

func tokenCmd() *cobra.Command {
	c := &cobra.Command{Use: "token", Short: "Manage API tokens"}
	c.AddCommand(tokenCreate(), tokenRevoke())
	return c
}

func tokenCreate() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use: "create <username>", Short: "Create an API token (raw value printed once)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			app, err := assembleFor(b)
			if err != nil {
				return err
			}
			raw, err := app.Users.CreateAPIToken(cmd.Context(), args[0], name)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), raw) // printed exactly once; never logged
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "cli-token", "token label")
	return cmd
}

// --- webhook commands (docs/WEBHOOKS.md) ---

func webhookCmd() *cobra.Command {
	c := &cobra.Command{Use: "webhook", Short: "Manage inbound webhooks"}
	c.AddCommand(webhookCreate(), webhookList(), webhookEnable(), webhookDisable(), webhookRotate(), webhookDelete())
	return c
}

// webhookApp boots the service graph and runs fn; every webhook command shares it.
func webhookApp(cmd *cobra.Command, fn func(b *boot, app *service.App) error) error {
	b, closeFn, err := bootstrap()
	if err != nil {
		return err
	}
	defer closeFn()
	app, err := assembleFor(b)
	if err != nil {
		return err
	}
	return fn(b, app)
}

func webhookCreate() *cobra.Command {
	var in service.WebhookCreateInput
	var maxSpam float32
	cmd := &cobra.Command{
		Use: "create", Short: "Create a webhook (URL path with secret printed once)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("max-spam") {
				in.MaxSpam = &maxSpam
			}
			return webhookApp(cmd, func(b *boot, app *service.App) error {
				res, err := app.Webhooks.Create(cmd.Context(), in)
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s/hooks/%s/%s\n", b.cfg.BaseOrigin, res.ID, res.Secret) // printed exactly once; never logged
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&in.Name, "name", "", "webhook name (bot display name)")
	cmd.Flags().StringVar(&in.RoomID, "room", "", "post into this room id")
	cmd.Flags().StringVar(&in.Username, "user", "", "post into a DM with this username")
	cmd.Flags().BoolVar(&in.Self, "self", false, "--user is your own account: skip the DM privacy gate")
	cmd.Flags().StringSliceVar(&in.CIDRs, "cidr", nil, "allowed source CIDR (repeatable); default any")
	cmd.Flags().Float32Var(&maxSpam, "max-spam", 0, "drop mail with X-Spam-Score above this")
	_ = cmd.MarkFlagRequired("name")
	return cmd
}

func webhookList() *cobra.Command {
	return &cobra.Command{
		Use: "list", Short: "List webhooks", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return webhookApp(cmd, func(_ *boot, app *service.App) error {
				rows, err := app.Webhooks.List(cmd.Context())
				if err != nil {
					return err
				}
				for _, w := range rows {
					state := "enabled"
					if !w.Enabled {
						state = "disabled"
					}
					last := "never"
					if w.LastUsedAt != nil {
						last = w.LastUsedAt.Format(time.RFC3339)
					}
					fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\troom=%s\tlast=%s\n", w.ID, w.Name, state, w.RoomID, last)
				}
				return nil
			})
		},
	}
}

func webhookToggle(use, short string, enabled bool) *cobra.Command {
	return &cobra.Command{
		Use: use + " <webhook-id>", Short: short, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return webhookApp(cmd, func(_ *boot, app *service.App) error {
				return app.Webhooks.SetEnabled(cmd.Context(), args[0], enabled)
			})
		},
	}
}

func webhookEnable() *cobra.Command  { return webhookToggle("enable", "Enable a webhook", true) }
func webhookDisable() *cobra.Command { return webhookToggle("disable", "Disable a webhook", false) }

func webhookRotate() *cobra.Command {
	return &cobra.Command{
		Use: "rotate <webhook-id>", Short: "Issue a new secret (old one dies immediately)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return webhookApp(cmd, func(b *boot, app *service.App) error {
				secret, err := app.Webhooks.Rotate(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s/hooks/%s/%s\n", b.cfg.BaseOrigin, args[0], secret)
				return nil
			})
		},
	}
}

func webhookDelete() *cobra.Command {
	return &cobra.Command{
		Use: "delete <webhook-id>", Short: "Delete a webhook (bot is disabled; history stays)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return webhookApp(cmd, func(_ *boot, app *service.App) error {
				return app.Webhooks.Delete(cmd.Context(), args[0])
			})
		},
	}
}

func tokenRevoke() *cobra.Command {
	return &cobra.Command{
		Use: "revoke <token-id>", Short: "Revoke an API token", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, closeFn, err := bootstrap()
			if err != nil {
				return err
			}
			defer closeFn()
			return b.q.RevokeAPITokenByID(cmd.Context(), args[0])
		},
	}
}
