package cmd

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"deduplicator/db"
)

// errFriendlyPathNotFound aborts a path edit when the mapping is absent.
var errFriendlyPathNotFound = errors.New("friendly path not found")

// HandleManage handles the manage command
func HandleManage(dbConn *sql.DB, args []string) error {
	verbose, trimmedArgs := extractManageFlags(args)
	if len(trimmedArgs) < 1 {
		cmd := FindCommand("manage")
		if cmd != nil {
			ShowCommandHelp(*cmd)
			return nil
		}
		return fmt.Errorf("manage command requires a subcommand")
	}

	if trimmedArgs[0] == "help" || trimmedArgs[0] == "--help" {
		cmd := FindCommand("manage")
		if cmd != nil {
			ShowCommandHelp(*cmd)
			return nil
		}
	}

	subcommand := trimmedArgs[0]
	args = trimmedArgs

	if verbose {
		info := currentDBInfo()
		fmt.Printf("VERBOSE: manage %s (db=%s@%s:%s/%s)\n", subcommand, info.User, info.Host, info.Port, info.Name)
	}

	switch subcommand {
	case "server-list":
		hosts, err := db.ListHosts(dbConn)
		if err != nil {
			if verbose {
				info := currentDBInfo()
				return fmt.Errorf("error listing servers (db=%s@%s:%s/%s): %v", info.User, info.Host, info.Port, info.Name, err)
			}
			return fmt.Errorf("error listing servers: %v", err)
		}
		if len(hosts) == 0 {
			fmt.Println("No servers found. Use 'deduplicator manage server-add' to add a server.")
			return nil
		}
		fmt.Printf("%-20s %-30s %-15s\n", "NAME", "HOSTNAME", "IP")
		fmt.Println(strings.Repeat("-", 70))
		for _, host := range hosts {
			fmt.Printf("%-20s %-30s %-15s\n", host.Name, host.Hostname, host.IP)
		}
		return nil

	case "server-add":
		if len(args) < 2 {
			fmt.Println("Usage: deduplicator manage server-add \"Friendly server name\" --hostname <hostname> --ip <ip>")
			return nil
		}
		name := args[1]
		hostname := ""
		ip := ""
		for i := 2; i < len(args); i++ {
			if args[i] == "--hostname" && i+1 < len(args) {
				hostname = args[i+1]
				i++
			} else if args[i] == "--ip" && i+1 < len(args) {
				ip = args[i+1]
				i++
			}
		}
		if hostname == "" {
			fmt.Println("--hostname is required")
			return nil
		}
		if err := db.AddHost(dbConn, name, hostname, ip, "", nil); err != nil {
			return fmt.Errorf("error adding server: %v", err)
		}
		fmt.Printf("Server '%s' added successfully\n", name)
		return nil

	case "server-edit":
		// Check for specific help request for server-edit
		if len(args) >= 2 && (args[1] == "--help" || args[1] == "help") { // Handles 'manage server-edit --help'
			cmd := FindCommand("manage server-edit")
			if cmd != nil {
				ShowCommandHelp(*cmd)
				return nil
			}
			// Fallback if specific command not found (should not happen)
			fmt.Println("Usage: deduplicator manage server-edit \"Current friendly name\" [--new-friendly-name <new name>] [--hostname <hostname>] [--ip <ip>]")
			return nil
		}
		if len(args) >= 3 && (args[2] == "--help" || args[2] == "help") { // Handles 'manage server-edit <name> --help'
			cmd := FindCommand("manage server-edit")
			if cmd != nil {
				ShowCommandHelp(*cmd)
				return nil
			}
			// Fallback
			fmt.Println("Usage: deduplicator manage server-edit \"Current friendly name\" [--new-friendly-name <new name>] [--hostname <hostname>] [--ip <ip>]")
			return nil
		}

		if len(args) < 2 {
			// This case should ideally be caught by the help checks above if args is just ['server-edit']
			// but as a fallback, or if only 'server-edit' is passed.
			cmd := FindCommand("manage server-edit") // Show specific help if available
			if cmd != nil {
				ShowCommandHelp(*cmd)
			} else {
				fmt.Println("Usage: deduplicator manage server-edit \"Current friendly name\" [--new-friendly-name <new name>] [--hostname <hostname>] [--ip <ip>]")
			}
			return nil
		}
		currentName := args[1]
		newFriendlyName := ""
		hostname := ""
		ip := ""
		for i := 2; i < len(args); i++ {
			if args[i] == "--new-friendly-name" && i+1 < len(args) {
				newFriendlyName = args[i+1]
				i++
			} else if args[i] == "--hostname" && i+1 < len(args) {
				hostname = args[i+1]
				i++
			} else if args[i] == "--ip" && i+1 < len(args) {
				ip = args[i+1]
				i++
			}
		}
		host, err := db.GetHost(dbConn, currentName)
		if err != nil {
			return fmt.Errorf("error fetching server '%s': %v", currentName, err)
		}

		// If new values are not provided, keep the existing ones
		finalFriendlyName := host.Name
		if newFriendlyName != "" {
			finalFriendlyName = newFriendlyName
		}

		finalHostname := host.Hostname
		if hostname != "" {
			finalHostname = hostname
		}

		finalIP := host.IP
		if ip != "" {
			finalIP = ip
		}

		if err := db.UpdateHost(dbConn, currentName, finalFriendlyName, finalHostname, finalIP, host.RootPath, host.Settings); err != nil {
			return fmt.Errorf("error updating server: %v", err)
		}
		fmt.Printf("Server '%s' (now '%s') updated successfully\n", currentName, finalFriendlyName)
		return nil

	case "server-delete":
		if len(args) != 2 {
			fmt.Println("Usage: deduplicator manage server-delete \"Friendly server name\"")
			return nil
		}
		name := args[1]
		if err := db.DeleteHost(dbConn, name); err != nil {
			return fmt.Errorf("error deleting server: %v", err)
		}
		fmt.Printf("Server '%s' deleted successfully\n", name)
		return nil

	case "path-list":
		if len(args) != 2 {
			fmt.Println("Usage: deduplicator manage path-list <server name>")
			return nil
		}
		host, err := db.GetHost(dbConn, args[1])
		if err != nil {
			return fmt.Errorf("error fetching server: %v", err)
		}
		paths, err := host.GetPaths()
		if err != nil {
			return fmt.Errorf("error decoding paths: %v", err)
		}
		if len(paths) == 0 {
			fmt.Println("No paths found for this server.")
			return nil
		}
		fmt.Printf("%-20s %s\n", "FRIENDLY NAME", "ABSOLUTE PATH")
		fmt.Println(strings.Repeat("-", 60))
		for friendly, abs := range paths {
			fmt.Printf("%-20s %s\n", friendly, abs)
		}
		return nil

	case "path-add":
		if len(args) != 4 {
			fmt.Println("Usage: deduplicator manage path-add <server name> <friendly path name> <absolute path>")
			return nil
		}
		serverName, friendly, abs := args[1], args[2], args[3]
		err := db.UpdateHostPaths(dbConn, serverName, func(paths map[string]string) error {
			paths[friendly] = abs
			return nil
		})
		if err != nil {
			if errors.Is(err, db.ErrHostNotFound) {
				return fmt.Errorf("error fetching server: %v", err)
			}
			return fmt.Errorf("error updating paths: %v", err)
		}
		fmt.Printf("Path '%s' added to server '%s'\n", friendly, serverName)
		return nil

	case "path-delete":
		if len(args) != 3 {
			fmt.Println("Usage: deduplicator manage path-delete <server name> <friendly path name>")
			return nil
		}
		serverName, friendly := args[1], args[2]
		removedRoot, deletedRows, found, err := db.DeleteHostPath(dbConn, serverName, friendly)
		if err != nil {
			if errors.Is(err, db.ErrHostNotFound) {
				return fmt.Errorf("error fetching server: %v", err)
			}
			return fmt.Errorf("error deleting path: %v", err)
		}
		if !found {
			fmt.Printf("Path '%s' not found for server '%s'\n", friendly, serverName)
			return nil
		}
		fmt.Printf("Path '%s' deleted from server '%s'; removed %d file rows rooted at %s\n", friendly, serverName, deletedRows, removedRoot)
		return nil

	case "path-edit":
		if len(args) != 4 {
			fmt.Println("Usage: deduplicator manage path-edit <server name> <friendly path name> <new absolute path>")
			return nil
		}
		serverName, friendly, newAbs := args[1], args[2], args[3]
		err := db.UpdateHostPaths(dbConn, serverName, func(paths map[string]string) error {
			if _, ok := paths[friendly]; !ok {
				return errFriendlyPathNotFound
			}
			paths[friendly] = newAbs
			return nil
		})
		if errors.Is(err, errFriendlyPathNotFound) {
			fmt.Printf("Path '%s' not found for server '%s'\n", friendly, serverName)
			return nil
		}
		if err != nil {
			if errors.Is(err, db.ErrHostNotFound) {
				return fmt.Errorf("error fetching server: %v", err)
			}
			return fmt.Errorf("error updating paths: %v", err)
		}
		fmt.Printf("Path '%s' updated for server '%s'\n", friendly, serverName)
		return nil

	case "group-add":
		if len(args) < 2 {
			fmt.Println("Usage: deduplicator manage group-add <group name> [--min-copies N] [--max-copies N] [--description \"...\"]")
			return nil
		}
		groupName := args[1]
		minCopies := 2
		var maxCopies *int
		description := ""

		for i := 2; i < len(args); i++ {
			if args[i] == "--min-copies" && i+1 < len(args) {
				fmt.Sscanf(args[i+1], "%d", &minCopies)
				i++
			} else if args[i] == "--max-copies" && i+1 < len(args) {
				var max int
				fmt.Sscanf(args[i+1], "%d", &max)
				maxCopies = &max
				i++
			} else if args[i] == "--description" && i+1 < len(args) {
				description = args[i+1]
				i++
			}
		}

		if err := db.CreatePathGroup(dbConn, groupName, description, minCopies, maxCopies); err != nil {
			return fmt.Errorf("error creating path group: %v", err)
		}
		fmt.Printf("Path group '%s' created successfully\n", groupName)
		return nil

	case "group-list":
		groups, err := db.ListPathGroups(dbConn)
		if err != nil {
			return fmt.Errorf("error listing path groups: %v", err)
		}
		if len(groups) == 0 {
			fmt.Println("No path groups found. Use 'deduplicator manage group-add' to create a group.")
			return nil
		}
		fmt.Printf("%-20s %-10s %-10s %s\n", "GROUP NAME", "MIN COPIES", "MAX COPIES", "DESCRIPTION")
		fmt.Println(strings.Repeat("-", 80))
		for _, group := range groups {
			maxStr := "unlimited"
			if group.MaxCopies != nil {
				maxStr = fmt.Sprintf("%d", *group.MaxCopies)
			}
			fmt.Printf("%-20s %-10d %-10s %s\n", group.Name, group.MinCopies, maxStr, group.Description)
		}
		return nil

	case "group-delete":
		if len(args) != 2 {
			fmt.Println("Usage: deduplicator manage group-delete <group name>")
			return nil
		}
		groupName := args[1]
		if err := db.DeletePathGroup(dbConn, groupName); err != nil {
			return fmt.Errorf("error deleting path group: %v", err)
		}
		fmt.Printf("Path group '%s' deleted successfully\n", groupName)
		return nil

	case "group-add-path":
		if len(args) < 4 {
			fmt.Println("Usage: deduplicator manage group-add-path <group name> <host name> <friendly path> [--priority N]")
			return nil
		}
		groupName, hostName, friendlyPath := args[1], args[2], args[3]
		priority := 100

		for i := 4; i < len(args); i++ {
			if args[i] == "--priority" && i+1 < len(args) {
				fmt.Sscanf(args[i+1], "%d", &priority)
				i++
			}
		}

		if err := db.AddPathToGroup(dbConn, groupName, hostName, friendlyPath, priority); err != nil {
			return fmt.Errorf("error adding path to group: %v", err)
		}
		fmt.Printf("Path '%s:%s' added to group '%s' with priority %d\n", hostName, friendlyPath, groupName, priority)
		return nil

	case "group-remove-path":
		if len(args) != 3 {
			fmt.Println("Usage: deduplicator manage group-remove-path <host name> <friendly path>")
			return nil
		}
		hostName, friendlyPath := args[1], args[2]
		if err := db.RemovePathFromGroup(dbConn, hostName, friendlyPath); err != nil {
			return fmt.Errorf("error removing path from group: %v", err)
		}
		fmt.Printf("Path '%s:%s' removed from its group\n", hostName, friendlyPath)
		return nil

	case "group-show":
		if len(args) != 2 {
			fmt.Println("Usage: deduplicator manage group-show <group name>")
			return nil
		}
		groupName := args[1]
		group, err := db.GetPathGroup(dbConn, groupName)
		if err != nil {
			return fmt.Errorf("error getting path group: %v", err)
		}

		maxStr := "unlimited"
		if group.MaxCopies != nil {
			maxStr = fmt.Sprintf("%d", *group.MaxCopies)
		}

		fmt.Printf("Group: %s\n", group.Name)
		fmt.Printf("Description: %s\n", group.Description)
		fmt.Printf("Min Copies: %d\n", group.MinCopies)
		fmt.Printf("Max Copies: %s\n", maxStr)
		fmt.Printf("Created: %s\n\n", group.CreatedAt.Format("2006-01-02 15:04:05"))

		members, err := db.ListGroupMembers(dbConn, groupName)
		if err != nil {
			return fmt.Errorf("error listing group members: %v", err)
		}

		if len(members) == 0 {
			fmt.Println("No paths in this group yet.")
			return nil
		}

		fmt.Printf("%-20s %-20s %-10s\n", "HOST", "FRIENDLY PATH", "PRIORITY")
		fmt.Println(strings.Repeat("-", 60))
		for _, member := range members {
			fmt.Printf("%-20s %-20s %-10d\n", member.HostName, member.FriendlyPath, member.Priority)
		}
		return nil

	default:
		fmt.Println("Unknown or unsupported manage subcommand.")
		return nil
	}
}

// extractManageFlags removes manage-level flags (currently --verbose/-v) and
// returns the flag state along with the remaining args.
func extractManageFlags(args []string) (bool, []string) {
	verbose := false
	remaining := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "--verbose" || arg == "-v" {
			verbose = true
			continue
		}
		remaining = append(remaining, arg)
	}
	return verbose, remaining
}
