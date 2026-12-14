// daily_digest: a TypeScript cron job that owns its own queued task.
import { cron } from "@harnest/unit";

export default cron({
  description: "Summarise yesterday's open tickets for the support team.",
  schedule: "0 8 * * 1-5",
  maxRetries: 2,
  run(ctx) {
    ctx.log("info", "building digest");
    return { open: 2 };
  },
});
