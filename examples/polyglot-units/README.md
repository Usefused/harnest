# Polyglot units

A support agent whose tools, task, and cron job are written in Go beside a
Python tool and task:

| File | Language | Shows |
| --- | --- | --- |
| `tools/lookup_order.py` | Python | An ordinary tool |
| `tools/refund_order.go` | Go | Pausing mid-call for human approval, reading a secret with `os.Getenv`, and queuing a task after success |
| `tools/void_order.go` | Go | A declared approval: Harnest asks before every call |
| `tasks/send_receipt.go` | Go | A queued task that queues a Python task |
| `tasks/record_refund.py` | Python | A Python task a Go unit defers |
| `cron/nightly_reconcile.go` | Go | A scheduled job that owns its own task |
| `lib/payments.go` | Go | Code shared by the Go units |

Go 1.22 or newer must be on `PATH` to compile. The compiled artifact carries
the built binary, so serving it does not need Go.

```bash
harnest units sync          # once, so your editor resolves the unit import
harnest test .              # compiles Python and Go units together
harnest serve .
```

Switch `spec.units.go.mode` in `config.yaml` to `serve` to keep one Go process
running for all calls instead of starting one per call.
