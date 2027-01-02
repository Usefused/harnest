import {el, field, select} from "./ui.js";

/** Disabled hidden controls cannot veto another mode's native form validation. */
export function activeField(control, active, required=false) {
  control.parentElement.hidden=!active;
  control.disabled=!active;
  control.required=active&&required;
}

/** Ask only for what the chosen component needs. The server adds the project's language. */
export function componentFields(kind, form, {files=[],language="",metrics=[]}={}) {
  const fields={
    cron:()=>cronFields(form,files,language),
    mcp:()=>connectionFields(form),
    eval:()=>evaluationFields(form,metrics),
  };
  const notes={
    sandbox:"Assign the sandbox by its name in config.yaml or in your agent's source.",
    subagent:"Creates subagents/<name>/instructions.md. The agent finds it automatically.",
    plugin:"Creates agent-plugins/<name>/plugin.json. Put its skills and MCP connections in the same folder.",
  };
  if(notes[kind])form.append(el("p",notes[kind],"empty-note"));
  return fields[kind]?.()||(()=>({}));
}

/** Offer the triggers of `harnest add cron` and submit only the values of the chosen one. */
export function cronFields(form, files, language) {
  const tasks=files.filter(p=>/^tasks\/[^_][^/]*\.(go|ts|js|py|yaml)$/.test(p)).map(p=>{const name=p.slice(6).replace(/\.[a-z]+$/,"");return [name,name];});
  const targets=[["schedule","At fixed times"],["prompt","When code asks · run a prompt"]];
  if(tasks.length)targets.push(["task","When code asks · start an existing task"]);
  // The Go SDK schedules tasks and prompts, but has no function of its own for a target.
  if(language!=="go")targets.push(["function","When code asks · call a new function"]);
  const target=select(form,"Trigger",targets,"schedule");
  const schedule=field(form,"UTC schedule","0 9 * * *",{hint:"Five fields: minute hour day month weekday. Runs at 09:00 UTC by default."});
  const task=select(form,"Existing task",tasks);
  const managed=select(form,"Who can schedule it",[["code","Only your code"],["agent","Your code and the agent itself"]],"code");
  const note=el("p","","empty-note");form.append(note);
  const update=()=>{
    const fixed=target.value==="schedule";
    activeField(schedule,fixed,true);activeField(task,target.value==="task",true);activeField(managed,!fixed);
    note.textContent=fixed?"Creates a function that runs at these times while the agent is served.":"Creates a target without fixed times. A tool or another part of your code creates its jobs.";
  };
  target.addEventListener("change",update);update();
  return ()=>target.value==="schedule"?{target:"schedule",schedule:schedule.value}
    :{target:target.value,agent_managed:managed.value==="agent",...(target.value==="task"?{task:task.value}:{})};
}

/** Take the address of a server and the name of its token, never the token. */
function connectionFields(form) {
  const url=field(form,"MCP server URL","",{type:"url",required:true,placeholder:"https://your-server.example/mcp"});
  const token=field(form,"Token environment variable (optional)","",{placeholder:"MCP_API_TOKEN",hint:"Stores only the name of the variable, never the secret."});
  return ()=>({url:url.value,token_env:token.value});
}

/** Display backend prerequisites alongside CLI-owned metric IDs, including custom scorers. */
export function evaluationFields(form, metrics) {
  const metric=select(form,"Evaluation metric",metrics.map(item=>[item.id,`${item.label} · ${item.backend}`]),"response_match_score");
  form.append(el("p","Criteria apply to all evaluation sets, and existing settings stay. Judge and simulator metrics need a configured model. Custom creates a scorer in the project's language. Evaluations call the agent's model and tools.","empty-note"));
  return ()=>({metric:metric.value});
}

/** Show the options of a check and submit them only for evaluations. */
export function checkFields(form, action) {
  const trajectory=select(form,"Tool trajectory matching",[["business","Business · required calls in order"],["strict","Strict · exact authored call sequence"]],"business");
  const hint=el("p","","empty-note");form.append(hint);
  const update=()=>{
    activeField(trajectory,action.value==="eval");
    const notes={eval:"Evaluations call the agent's configured models and tools. Business matching allows extra calls.",smoke:"Smoke tests call the agent's configured models and tools."};
    hint.textContent=notes[action.value]||"Runs offline on the project as it is on disk.";
  };
  form.addEventListener("change",update);update();
  return ()=>action.value==="eval"?{eval_trajectory:trajectory.value}:{};
}
