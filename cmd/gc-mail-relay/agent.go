package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gastownhall/gascity/internal/mailrelay/agent"
	"github.com/spf13/cobra"
)

// newAgentCommands returns a city's verbs: keygen, send, run and door-token.
// Settings come from a settings file, the environment read through getenv,
// and flags.
func newAgentCommands(getenv func(string) string) []*cobra.Command {
	return []*cobra.Command{newKeygenCommand(getenv), newSendCommand(getenv), newRunCommand(getenv), newDoorTokenCommand(getenv)}
}

func addSettingFlags(cmd *cobra.Command) {
	for _, s := range agent.SettingUsage {
		cmd.Flags().String(s.Name, "", fmt.Sprintf("%s (env %s)", s.Usage, agent.EnvName(s.Name)))
	}
}

func resolveSettings(cmd *cobra.Command, getenv func(string) string) (agent.Settings, error) {
	given := make(map[string]string)
	for _, s := range agent.SettingUsage {
		if f := cmd.Flags().Lookup(s.Name); f != nil && f.Changed {
			given[s.Name] = f.Value.String()
		}
	}
	return agent.ResolveSettings(getenv, given)
}

func newKeygenCommand(getenv func(string) string) *cobra.Command {
	var rotate bool
	cmd := &cobra.Command{
		Use:   "keygen",
		Short: "Make this city's encryption key and its signed key statement",
		Long: `Make this city's encryption key in the encryption key folder, with its key
statement signed by the city's signing key, and print the public key.
keygen never overwrites a key: with a key present it refuses unless --rotate
is given, which adds a new key with a new key id and keeps the old one, so
mail sealed to it still opens. keygen contacts nobody.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := resolveSettings(cmd, getenv)
			if err != nil {
				return err
			}
			_, err = agent.Keygen(s, rotate, cmd.OutOrStdout())
			return err
		},
	}
	addSettingFlags(cmd)
	cmd.Flags().BoolVar(&rotate, "rotate", false, "add a new key beside the existing ones")
	return cmd
}

func newSendCommand(getenv func(string) string) *cobra.Command {
	return sendCommand(getenv, agent.Send)
}

// sendCommand is the send verb, handing the mail its arguments name to send.
func sendCommand(getenv func(string) string, send func(context.Context, agent.Settings, agent.Deps, agent.Outgoing) (string, error)) *cobra.Command {
	var from, subject, message string
	var notify bool
	var files []string
	cmd := &cobra.Command{
		Use:   "send <city>/<address>",
		Short: "Seal a mail to a peer city and post it to the relay",
		Long: `Seal a mail to a peer city's newest key and post it to the relay. The peer's
key statement must verify under the peer's pinned signing key and must not be
older than the newest one seen. Prints the mail's id.

Each --file rides inside the sealed mail with its name, size and sha256. The
receiving agent checks each sha256, saves the files in its state folder and
files the mail with each file's path, size and sha256 in place of the files;
an older receiving agent files them in base64 under the body instead. A mail
carries at most 16 files, and the body with its files in base64 fits 131071
bytes: about 94 KiB of files with an empty body. A file that does not fit,
cannot be read, is not a regular file or has an unfit name refuses the whole
mail before anything is sent.

Use --notify only after the receiving relay agent and gc support sealed
turn requests. Older agents cannot file mail with this flag. The relay's
receipt confirms submission only. The recipient's city decides the turn.

With --notify, an older receiving agent files neither the mail nor its files.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveSettings(cmd, getenv)
			if err != nil {
				return err
			}
			if from == "" {
				from = defaultSender(getenv)
			}
			id, err := send(cmd.Context(), s, agent.Deps{Log: cmd.ErrOrStderr()}, agent.Outgoing{
				To: args[0], From: from, Subject: subject, Body: message, Notify: notify, Files: files,
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), id)
			return err
		},
	}
	addSettingFlags(cmd)
	cmd.Flags().StringVar(&from, "from", "", `sender address in this city (default: $GC_ALIAS, $GC_AGENT, $GC_SESSION_ID, or "human")`)
	cmd.Flags().StringVarP(&subject, "subject", "s", "", "subject line (required)")
	cmd.Flags().StringVarP(&message, "message", "m", "", "body text")
	cmd.Flags().BoolVar(&notify, "notify", false, "request a turn if the recipient's wake list names this city (requires an updated receiver)")
	cmd.Flags().StringArrayVar(&files, "file", nil, "a file the mail carries; repeat for more")
	return cmd
}

// defaultSender is the sender gc itself names for a mail to another city.
func defaultSender(getenv func(string) string) string {
	for _, name := range []string{"GC_ALIAS", "GC_AGENT", "GC_SESSION_ID"} {
		if v := getenv(name); v != "" {
			return v
		}
	}
	return "human"
}

func newRunCommand(getenv func(string) string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Receive this city's mail from the relay until stopped",
		Long: `Publish this city's newest key statement, then keep one signed read open at
the relay. Each mail is opened and checked, filed in the city's inbox through
the city's own API before the agent moves its place. For mail sent with
--notify, gc mail notify requests a turn only if the recipient's mail_wake_from
lists the peer city whose key signed the mail. With a socket path the agent
answers gc's health probe on it.

A gc mail notify that fails, or runs longer than --tell-limit, is tried again
5 and then 15 minutes later, also by the next run after a stop. Later mail is
filed meanwhile. At most two of these commands run at once, one for any one
recipient, and none for a mail that has been read since. After three failed
tries the log has one tell-gave-up line with the mail's id.

With a door address, a loopback address and port, the agent also takes the
city's own gc mail send to peer cities there, and gc mail reply to their mail:
it seals each mail as this city and posts it to the relay. The door answers
that one call, and only with the door token, which run makes anew in the state
folder at each start, removes when it stops, and door-token hands to gc. Every
other call through the door is refused. If the agent stops without removing
the token, another local user could listen on the door's port and read what
gc sends there; a token taken that way is refused once run starts again.

The door defaults to --door-notify off so gc retries --notify as plain mail.
Set recipient wake lists and upgrade gc and the relay agent at every receiving
city before starting with --door-notify on. Older agents discard flagged mail.
Before rolling a receiver back, turn off all doors that send to it and let
the upgraded receiver finish filing outstanding mail.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := resolveSettings(cmd, getenv)
			if err != nil {
				return err
			}
			return agent.Run(cmd.Context(), s, agent.Deps{Log: cmd.ErrOrStderr()})
		},
	}
	addSettingFlags(cmd)
	return cmd
}

func newDoorTokenCommand(getenv func(string) string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "door-token",
		Short: "Print the door token as gc reads a context's credential command",
		Long: `Print the token the door asks of gc, as the one line of JSON gc reads from a
context's credential_command: the token and an expiry an hour ahead. run makes
a new token in the state folder each time it starts with a door and removes it
when it stops; door-token only reads it. A context that sends a peer city's mail through the door names
the peer's relay id as its city:

  [[context]]
  name = "beta"
  city = "beta"
  url = "http://127.0.0.1:8471"
  credential_command = "gc-mail-relay door-token --config /path/to/agent.toml"

Through that context gc mail send reaches the peer, and so does gc mail reply
to a mail from the peer; every other call is refused.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := resolveSettings(cmd, getenv)
			if err != nil {
				return err
			}
			credential, err := agent.DoorCredential(s, time.Now())
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(credential)
		},
	}
	addSettingFlags(cmd)
	return cmd
}
