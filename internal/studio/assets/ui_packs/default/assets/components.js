import {el, field, select} from "./ui.js";

/** Disabled hidden controls cannot veto another mode's native form validation. */
export function activeField(control, active, required=false) {
  control.parentElement.hidden=!active;
  control.disabled=!active;
  control.required=active&&required;
}

/** Use native controls and serialize only the fields relevant to the chosen mode. */
export function cronFields(form, files) {
  const tasks=files.filter(p=>/^tasks\/[^_][^/]*\.(go|ts|js|py)$/.test(p)).map(p=>{const name=p.slice(6).replace(/\.(go|ts|js|py)$/,"");return [name,name];});
  const modes=[["fixed","Fixed schedule · new cron function"],["dynamic","Dynamic target · schedule from code"]];
  if(tasks.length)modes.push(["existing","Schedule an existing task"]);
  const mode=select(form,"Schedule mode",modes,"fixed");
  const schedule=field(form,"UTC schedule","0 9 * * *",{hint:"Five fields: minute hour day month weekday. Runs at 09:00 UTC by default."});
  const task=select(form,"Existing task",tasks);
  const args=field(form,"Arguments (JSON object)",'{"payload": "scheduled"}',{multiline:true,rows:3,hint:"Match the task parameters. Never include credentials or private input."});
  const queue=field(form,"Queue","default",{required:true});
  const retries=field(form,"Maximum retries","3",{type:"number",min:0,max:100,required:true});
  const note=el("p","","empty-note");form.append(note);
  /** Explain when a separate target is useful and show the tool-side API. */
  const update=()=>{
    const dynamic=mode.value==="dynamic", existing=mode.value==="existing";
    activeField(schedule,!dynamic,true);activeField(args,!dynamic,true);
    activeField(task,existing,true);
    activeField(queue,!existing,true);activeField(retries,!existing,true);
    // Custom tools can also schedule tasks directly without creating a separate target.
    note.textContent=dynamic?"Creates a target without a fixed schedule. From a Python tool, use await ctx.cron.create(name=..., target=..., schedule=..., arguments=...). Existing tasks and inline functions need no extra cron file.":"Configure task and cron storage before serving. Existing tasks retain their own queue and retry policy. Compile to validate arguments against the target task.";
  };
  mode.addEventListener("change",update);update();
  return ()=>({mode:mode.value,...(mode.value==="dynamic"?{}:{schedule:schedule.value,arguments:args.value}),...(mode.value==="existing"?{task:task.value}:{queue:queue.value,max_retries:retries.value})});
}

/** Keep persistence and private-input prerequisites visible before source is created. */
export function runtimeFields(kind, form, files) {
  // New units should match the project unless the author explicitly picks another SDK.
  if(["tool","task","cron"].includes(kind)) {
    const extensions = {go:"go", py:"py", ts:"ts", js:"js", mts:"ts", mjs:"js"};
    const root = Object.keys(extensions).find(ext => files.includes("agent."+ext));
    const lang = select(form,"Unit language",[["go","Go"],["py","Python"],["ts","TypeScript"],["js","JavaScript"]],extensions[root] || "go");
    // Only scheduled units need a trigger.
    const read = kind==="cron" ? cronFields(form,files) : () => ({});
    return () => ({ ...read(), lang:lang.value });
  }
  if(kind==="task-storage") {
    const provider=select(form,"Provider",[["memory","Memory · local development only"],["postgres","Postgres · durable tasks and schedules"],["redis","Redis · requires configured persistence"]]);
    form.append(el("p","Each storage role must have one provider. Replace existing task/cron declarations before compiling. Managed environments include both drivers. Sync the environment, then supply DATABASE_URL for Postgres or REDIS_URL for Redis. Direct Python installations need the matching Harnest extra.","empty-note"));
    return ()=>({provider:provider.value});
  }
  if(kind==="client-input")form.append(el("p","Define the private schema and implement its async handler before serving. The first handler parameter is private; only the fixed response is sent to the model. Do not log or store the submitted input. Pending input requires the same server process.","empty-note"));
  return ()=>({});
}

/** Display backend prerequisites alongside CLI-owned metric IDs, including custom scorers. */
export function evaluationFields(form, metrics) {
  const metric=select(form,"Evaluation metric",metrics.map(item=>[item.id,`${item.label} · ${item.backend}`]),"response_match_score");
  form.append(el("p","Runs on the built-in Harnest Loop evaluator. Criteria apply to all evaluation sets and existing settings are preserved. Judge and simulator presets need provider configuration. Custom creates a Go scorer stub under lib/. Live evaluations call the agent's model and tools.","empty-note"));
  return metric;
}

/** Expose validated CLI policies while excluding unrelated controls from requests. */
export function executionFields(form, action) {
  const input=field(form,"Prompt for the agent","",{multiline:true,rows:3,placeholder:"What can you help me with?"});
  const port=field(form,"Local server port","1907",{type:"number",min:1024,max:65535});
  const extension=field(form,"Extension package or slug","threadify",{placeholder:"threadify or a package name"});
  const trajectory=select(form,"Tool trajectory matching",[["business","Business · required calls in order"],["strict","Strict · exact authored call sequence"]],"business");
  const hint=el("p","","empty-note");form.append(hint);
  const update=()=>{
    activeField(input,action.value==="run",true);activeField(port,action.value==="serve",true);
    activeField(extension,action.value==="install-extension",true);
    activeField(trajectory,action.value==="eval");
    const notes={serve:`The server will listen at http://127.0.0.1:${port.value}. Watch command output for readiness.`,run:"Enable spec.interfaces.cli: true in config.yaml. Live calls use the agent's configured model and tools; results appear in the terminal.",eval:"Evaluations call the agent's configured models and tools. Business matching allows extra calls; strict matching requires the exact authored sequence.",sync:"Runs `harnest units sync` to refresh Go, Node, and Python unit SDK dependencies."};
    hint.textContent=notes[action.value]||"Commands use the project on disk. Results and failures appear in the terminal.";
  };
  form.addEventListener("change",update);update();
  return ()=>{
    const values={run:{input:input.value},serve:{port:Number(port.value)},"install-extension":{name:extension.value},eval:{eval_trajectory:trajectory.value},sync:{}};
    return values[action.value]||{};
  };
}
