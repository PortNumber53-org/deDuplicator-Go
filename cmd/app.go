package cmd

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"

	"deduplicator/db"
	"deduplicator/files"
	"deduplicator/lock"
	"deduplicator/mq"
)

// App represents the main application
type App struct {
	version string
	rabbit  *mq.RabbitMQ
	db      *sql.DB
}

// NewApp creates a new App instance
func NewApp(version string) *App {
	return &App{
		version: version,
	}
}

// HandleCommand processes and executes a command
func (a *App) HandleCommand(ctx context.Context, args []string) error {
	if len(args) < 2 {
		PrintUsage(a.version)
		return fmt.Errorf("no command provided")
	}

	// Check for help command
	if args[1] == "help" {
		if len(args) == 2 {
			PrintUsage(a.version)
			return nil
		}
		command := FindCommand(args[2])
		if command != nil {
			ShowCommandHelp(*command)
			return nil
		}
		return fmt.Errorf("unknown command: %s", args[2])
	}

	// Check if command exists and if help is requested
	if len(args) > 2 && args[2] == "help" {
		command := FindCommand(args[1])
		if command != nil {
			ShowCommandHelp(*command)
			return nil
		}
	}

	// Check for --help flag
	for i, arg := range args {
		if arg == "--help" && i > 0 {
			// If it's the main command
			if i == 1 {
				command := FindCommand(args[1])
				if command != nil {
					ShowCommandHelp(*command)
					return nil
				}
			} else if i > 1 {
				// It's a subcommand, try to find the combined command
				combinedCmd := args[1] + " " + args[2]
				command := FindCommand(combinedCmd)
				if command != nil {
					ShowCommandHelp(*command)
					return nil
				} else {
					// If combined command not found, show help for main command
					command := FindCommand(args[1])
					if command != nil {
						ShowCommandHelp(*command)
						return nil
					}
				}
			}
			break
		}
	}

	// Initialize RabbitMQ if needed
	if args[1] == "listen" || args[1] == "queue" {
		if os.Getenv("RABBITMQ_HOST") != "" {
			var err error
			a.rabbit, err = mq.NewRabbitMQ(a.version)
			if err != nil {
				log.Printf("Warning: Failed to connect to RabbitMQ: %v", err)
			} else {
				defer a.rabbit.Close()
				// Start listening for version updates in background
				if args[1] == "listen" {
					shutdown := a.rabbit.ListenForUpdates(ctx)
					go func() {
						select {
						case <-ctx.Done():
							return
						case <-shutdown:
							log.Println("Received version update notification, initiating graceful shutdown...")
							return
						}
					}()
				}
			}
		} else {
			return fmt.Errorf("RabbitMQ connection required but RABBITMQ_HOST not configured")
		}
	}

	// Handle commands that don't need database access
	switch args[1] {
	case "listen":
		<-ctx.Done() // Just wait for shutdown since we're already listening
		return nil
	case "queue":
		if len(args) < 3 {
			return fmt.Errorf("expected 'version' subcommand for queue command")
		}

		switch args[2] {
		case "version":
			if a.rabbit == nil {
				return fmt.Errorf("RabbitMQ connection not available")
			}
			return HandleQueueVersion(ctx, a.rabbit, a.version, a.version)
		default:
			return fmt.Errorf("unknown queue subcommand: %s", args[2])
		}
	}

	// Acquire flow-specific lock before proceeding. A held lock now returns a
	// clear error instead of panicking.
	var lockFile *lock.Lock
	acquireLock := func(flow string) error {
		candidate := lock.New(flow)
		if err := candidate.Acquire(); err != nil {
			return fmt.Errorf("cannot start %s: %v", flow, err)
		}
		lockFile = candidate
		return nil
	}
	switch args[1] {
	case "migrate", "createdb", "update", "hash":
		if err := acquireLock(args[1]); err != nil {
			return err
		}
		defer lockFile.Release()
	case "files":
		if len(args) > 2 {
			switch args[2] {
			case "prune":
				if err := acquireLock("prune"); err != nil {
					return err
				}
				defer lockFile.Release()
			case "hash", "hash-upgrade":
				if err := acquireLock(args[2]); err != nil {
					return err
				}
				defer lockFile.Release()
			}
		}
	}

	// Connect to database
	if err := a.connectDB(); err != nil {
		return fmt.Errorf("failed to connect to database: %v", err)
	}
	defer a.db.Close()

	// Destructive file operations also take a database-wide lock. The lock
	// files above protect this machine only; group commands change files on
	// other hosts, so runs must be serialized through the shared database.
	if args[1] == "files" && len(args) > 2 && needsOperationLock(args[2], args[3:]) {
		opLock, err := acquireOperationLock(ctx, a.db)
		if err != nil {
			return err
		}
		defer opLock.release()
	}

	// Execute command
	switch args[1] {
	case "migrate":
		return HandleMigrate(a.db, args[2:])
	case "createdb":
		log.Println("Warning: createdb command is deprecated, please use 'migrate up' instead")
		force := false
		for _, arg := range args[2:] {
			if arg == "--force" || arg == "-force" {
				force = true
			}
		}
		if force {
			return db.ResetDatabase(a.db)
		}
		// createdb now uses the same migrations as migrate up, so the two
		// commands can no longer create different schemas.
		return db.MigrateDatabase(a.db)
	case "hash":
		log.Println("Warning: hash command is deprecated, please use 'files hash' instead")
		return HandleFiles(ctx, a.db, append([]string{"hash"}, args[2:]...))
	case "update":
		// Parse update command flags
		flags := CreateFlagSets(a.version)
		updateCmd := flags["update"]
		if updateCmd == nil {
			return fmt.Errorf("update command flags are not configured")
		}
		if err := updateCmd.Parse(args[2:]); err != nil {
			return fmt.Errorf("error parsing update command flags: %v", err)
		}

		return files.ProcessStdin(ctx, a.db)
	case "problematic":
		hostname, err := os.Hostname()
		if err != nil {
			return fmt.Errorf("failed to get hostname: %v", err)
		}

		// Convert hostname to lowercase for consistency
		hostname = strings.ToLower(hostname)

		var hostName string
		err = a.db.QueryRow(`
			SELECT name
			FROM hosts
			WHERE LOWER(hostname) = LOWER($1)
		`, hostname).Scan(&hostName)
		if err != nil {
			if err == sql.ErrNoRows {
				return fmt.Errorf("no host found for hostname %s, please add it using 'deduplicator manage add'", hostname)
			}
			return err
		}

		return files.ListProblematicFiles(ctx, a.db, hostName)
	case "manage":
		return HandleManage(a.db, args[2:])
	case "files":
		return HandleFiles(ctx, a.db, args[2:])
	case "server":
		return HandleServer(ctx, a.db, args[2:])
	default:
		return fmt.Errorf("unknown command: %s", args[1])
	}
}

// connectDB establishes a connection to the database
func (a *App) connectDB() error {
	dbHost := os.Getenv("DB_HOST")
	if dbHost == "" {
		dbHost = "localhost"
	}

	dbPort := os.Getenv("DB_PORT")
	if dbPort == "" {
		dbPort = "5432"
	}

	dbUser := os.Getenv("DB_USER")
	if dbUser == "" {
		dbUser = "postgres"
	}

	dbName := os.Getenv("DB_NAME")
	if dbName == "" {
		dbName = "deduplicator"
	}

	dbPassword := os.Getenv("DB_PASSWORD")

	var err error
	a.db, err = db.Connect(dbHost, dbPort, dbUser, dbPassword, dbName)
	return err
}
