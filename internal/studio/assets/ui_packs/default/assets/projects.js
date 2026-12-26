/** Create, find and open agent projects. */
import {$, el, error, status, button, field, select, modal, preference} from "./ui.js";
import {initCommand} from "./commands.js";
import {agentName} from "./experience.js";

/** Share the open project through app, and return the actions other screens use. */
export function createProjects(app) {
const {state,api}=app;

/** Build every field before opening the dialog; submit one immutable initialization draft. */
function createProject(draft={}) {
  if(!app.connected() || !state.workspace) {status("Connect to your workspace before creating an agent.");return;}
  const content=el("div","","dialog-form");
  const prompt=field(content,"What should your agent do?",draft.prompt||"",{multiline:true,rows:4,placeholder:"Help customers track orders and resolve delivery issues…",maxLength:16000,hint:"Studio will prepare source changes for you to review. Leave blank to start from an empty project."});
  const model=field(content,"Builder model",draft.model||$("model").value,{placeholder:"provider/model",hint:"Uses the provider credentials configured on the Studio server."});
  const name=field(content,"Agent name",draft.name||agentName(draft.prompt||""),{placeholder:"research-assistant",required:true,pattern:"[a-z][a-z0-9\\-]{0,62}",maxLength:63});
  const advanced=el("details","","creation-options"),optionsHost=el("div","","dialog-form");advanced.append(el("summary","Project settings"),optionsHost);content.append(advanced);
  const directory=field(optionsHost,"Save in folder",draft.directory||state.workspace.path,{required:true,hint:"A new folder with the project name will be created here."});
  const browse=el("div");optionsHost.append(browse);
  const row=el("div","","dialog-grid");optionsHost.append(row);
  const language=select(row,"Authoring style",[["zero-code","Zero-code (YAML + Markdown)"],["go","Go (agent.go)"],["python","Python (agent.py)"],["ts","TypeScript (agent.ts)"]],draft.language||"zero-code");
  // The original agent inside a company CLI decides both.
  row.hidden=Boolean(state.workspace.cli.agent_pack);
  const profile=select(row,"Starting point",[["minimal","Minimal · just the essentials"],["guided","Guided · folder guides"],["example","Examples · optional sample files"]],draft.profile||"minimal");
  let named=Boolean(draft.name);name.addEventListener("input",()=>{named=true;});prompt.addEventListener("input",()=>{if(!named)name.value=agentName(prompt.value);});
  const snapshot=()=>({name:name.value,language:language.value,profile:profile.value,prompt:prompt.value,directory:directory.value,model:model.value});
  browse.append(button("Browse folders…",()=>{
    const saved=snapshot();
    return chooseFolder("Choose save location",saved.directory,path=>{createProject({...saved,directory:path});return false;},()=>createProject(saved));
  }));
  const preview=el("pre","","command-preview");optionsHost.append(preview);
  const update=()=>{preview.textContent=initCommand(state.workspace.cli,snapshot());};
  content.addEventListener("input",update);content.addEventListener("change",update);update();
  const form=modal("What will your agent do?","Create an editable Harnest project. Your description and initial source will be sent to the configured builder model to draft changes for review.","Create agent",async()=>{
    // Jobs outlive the dialog, so completion must never read mutable form controls.
    const saved=snapshot();
    const {prompt:description,model:builderModel,...options}=saved;
    if(description.trim() && !builderModel.trim())throw new Error("Choose a builder model before generating your agent, or leave the description blank to start with source.");
    $("model").value=builderModel;preference("model",builderModel);
    const job=await app.command({action:"init",...options});
    state.callbacks.set(job.id,async()=>{
      await app.refreshWorkspace();await app.openProject(job.project);
      if(description.trim() && state.project?.id===job.project) {$("prompt").value=description;app.showSide("assistant");app.sendPrompt({preventDefault(){}}).catch(error);}
    });
  });
  form.append(content);
}

/** Browse the local server filesystem using explicit path selection, including non-project parents. */
async function chooseFolder(title, initial, chosen, back) {
  let path;
  const form=modal(title,"Choose a folder on this computer. You can browse or enter an absolute path.","Choose this folder",async()=>{
    const checked=await api("folders?path="+encodeURIComponent(path.value));
    return await chosen(checked.path);
  });
  path=field(form,"Folder path",initial||state.workspace.path,{required:true});
  const controls=el("div","","folder-controls"), list=el("div","","folder-list"), note=el("p","","small muted");
  let ticket=0;
  const load=async target=>{
    const current=++ticket;
    const result=await api("folders?path="+encodeURIComponent(target));
    if(current!==ticket||!form.isConnected)return;
    path.value=result.path;list.replaceChildren();
    controls.replaceChildren(button("Go",()=>load(path.value)),button("Parent folder",()=>load(result.parent)));
    if(back)controls.append(button("Back",back));
    note.textContent=result.agent?"Harnest agent detected in this folder.":"Select a folder below or choose this location.";
    for(const folder of result.folders)list.append(button(folder.name+(folder.agent?" · Harnest agent":""),()=>load(folder.path),"folder-item"));
    if(!result.folders.length)list.append(el("p","No visible subfolders.","empty-note"));
  };
  controls.append(button("Go",()=>load(path.value)));
  form.append(controls,note,list);
  path.addEventListener("keydown",event=>{if(event.key==="Enter"){event.preventDefault();load(path.value).catch(error);}});
  await load(path.value);
}

/** Explicitly open an existing folder without changing the identity of any pending edit or job. */
function openFolder() {
  if(!app.connected() || !state.workspace) {status("Connect to your workspace before opening a folder.");return;}
  if(!app.canLeave())return;
  chooseFolder("Open an agent folder",preference("last-folder")||state.workspace.path,async path=>{
    const result=await api("project/open","POST",{path});
    preference("last-folder",path);await app.refreshWorkspace();await app.openProject(result.project,true);
  }).catch(error);
}

return {createProject,chooseFolder,openFolder};
}
