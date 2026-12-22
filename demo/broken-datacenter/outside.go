//go:build !machines

package main

func init() {
	commands = append(commands,
		command{"load", "place orders and write a receipt for each", loadCmd},
		command{"watch", "send an alert when the shop is unhealthy", watchCmd},
		command{"grade", "check a repaired shop against the receipts", gradeCmd},
		command{"agent-tool", "the one tool a repair agent gets (started by repair.sh)", agentToolCmd},
	)
}
