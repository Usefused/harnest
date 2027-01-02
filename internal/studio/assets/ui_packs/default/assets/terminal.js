/** Run commands and show their output. */
import {$, el, on, status, select, modal, renderCommandOutput, commandOutputText, copyCommandText} from "./ui.js";
import {commandText, jobCommand} from "./commands.js";
import {checkFields} from "./components.js";

/** Share the open project through app, and return the actions other screens use. */
export function createTerminal(app) {
const {state,api,studio}=app;
let pollTimer;

/** Launch fixed public CLI operations and reveal their actual output immediately. */
async function command(body) {
  const job=await api("command","POST",{project:state.project?.id||".",...body});
  state.jobId=job.id;state.jobs.push(job);$("terminal").hidden=false;renderJobs();
  status(`Running ${jobCommand(job)}…`);return job;
}

/** Keep validation in one place; serving, chat and extensions have dedicated screens. */
function checksMenu() {
  let action,options;
  const project=state.project.id;
  const form=modal("Check your agent","Run tests or evaluations against your saved project. Results appear in the terminal.","Run check",async()=>{
    if(state.dirty)throw new Error("Save your source changes before running checks.");
    await command({action:action.value,project,...options()});
  });
  action=select(form,"Action",[["test","Unit tests"],["smoke","Smoke tests"],["eval","Evaluations"]]);
  options=checkFields(form,action);
}

/** Poll with backoff while mounted and process completions exactly once. */
async function pollJobs() {
  if(app.lifecycle.signal.aborted)return;
  let delay=1000;
  try {
    state.jobs=(await api("jobs")).jobs;
    studio.state.publish("jobs",state.jobs);
    for(const job of state.jobs) {
      if(job.status==="running"||state.observed.has(job.id)) continue;
      state.observed.add(job.id);
      const callback=state.callbacks.get(job.id);state.callbacks.delete(job.id);
      if(job.status==="succeeded") {if(callback) await callback(job);else if(state.project?.id===job.project) await app.refreshProject();}
      if(job.status!=="succeeded"&&callback?.failed)callback.failed(job);
      if(job.id===state.jobId) status(job.status==="succeeded"?"Command completed successfully.":`Command ${job.status}. Check command output.`);
    }
    renderJobs();await app.experience.poll();
  } catch(problem) {if(app.lifecycle.signal.aborted||problem.status===401)return;delay=4000;$("connection-label").textContent="Reconnecting";status(problem.message);}
  if(!app.lifecycle.signal.aborted)pollTimer=setTimeout(pollJobs,delay);
}

/** End the polling loop before a reconnect starts a new one. */
function stopPolling() {clearTimeout(pollTimer);}

/** Preserve terminal selection and follow output only when the reader is near the end. */
function renderJobs() {
  const selector=$("job-select"), old=state.jobId;
  selector.replaceChildren();
  for(const job of state.jobs) {const option=el("option",`${jobCommand(job)} · ${job.status}`);option.value=job.id;selector.append(option);}
  state.jobId=state.jobs.some(j=>j.id===old)?old:state.jobs.at(-1)?.id;
  if(state.jobId) selector.value=state.jobId;
  const job=state.jobs.find(j=>j.id===state.jobId), output=$("job-output");
  renderCommandOutput(output,job?`$ ${commandText(job.argv)}\n\n${job.output||(job.status==="running"?"Starting command…":"The command finished without output.")}`:"Run a command to see output here.",job?.id);
  let workLink=$("open-runtime-work");
  if(!workLink) {workLink=el("a","Tasks & schedules ↗","button secondary");workLink.id="open-runtime-work";workLink.target="_blank";workLink.rel="noopener noreferrer";$("job-status").parentElement.append(workLink);}
  const portIndex=job?.argv.indexOf("--port")??-1, port=portIndex>=0?Number(job.argv[portIndex+1]):0;
  workLink.hidden=!(job?.serving && job.status==="running" && Number.isInteger(port) && port>0 && port<=65535);
  if(!workLink.hidden) workLink.href=`http://127.0.0.1:${port}/?view=work`;
  $("copy-output").disabled=!job;
  $("job-status").textContent=job?.status||"idle";$("stop-job").hidden=job?.status!=="running";
  const active=state.jobs.filter(j=>j.status==="running").length;$("running-count").textContent=active?`· ${active} running`:"";
}

/** Terminal visibility does not affect subprocess lifetime; Stop explicitly cancels ownership. */
function bindJobs() {
  on($("copy-output"),"click",()=>copyCommandText(commandOutputText($("job-output"))));
  $("show-terminal").addEventListener("click",()=>{$("terminal").hidden=!$("terminal").hidden;});
  $("close-terminal").addEventListener("click",()=>{$("terminal").hidden=true;});
  $("job-select").addEventListener("change",()=>{state.jobId=$("job-select").value;renderJobs();});
  on($("stop-job"),"click",async()=>{await api(`jobs/${state.jobId}/stop`,"POST");status("Command stopped.");});
}

return {command,checksMenu,pollJobs,stopPolling,renderJobs,bindJobs};
}
