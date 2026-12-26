/** Add, configure, delete and restore the parts of an agent. */
import {$, el, status, button, field, select, modal, preference} from "./ui.js";
import {projectRoot} from "./canvas.js";
import {componentFields} from "./components.js";

const folders={tool:"tools",subagent:"subagents",task:"tasks",lifecycle:"lifecycle",mcp:"mcp",skill:"skills",plugin:"agent-plugins",extension:"extensions",sandbox:"sandbox",cron:"cron",eval:"tests/evals"};

/** Find the canvas node of a new component. The project's language decides its file extension. */
export function createdNode(files,kind,name) {
  for(const base of [name,name.replaceAll("-","_")]) {
    const path=`${folders[kind]}/${base}`;
    const file=files.find(item=>item.startsWith(path+"."));
    if(file)return file;
    // Subagents are nodes of their own. All other folders are groups.
    if(files.some(item=>item.startsWith(path+"/")))return kind==="subagent"?files.find(item=>item.startsWith(path+"/")):`folder:${path}/`;
  }
  return null;
}

/** Share the open project through app, and return the actions other screens use. */
export function createCapabilities(app) {
const {state,api}=app;

/** Open the file behind a core component, or create the component as `harnest add` would. */
async function addComponent(kind,point) {
  if(!state.project) {app.createProject();return;}
  const item=state.workspace.catalog.find(c=>c.kind===kind);
  if(!item) return;
  if(kind==="source") {newFile();return;}
  if(kind==="transports") {await configureTransports();return;}
  const path=coreFile(item);
  if(path) {await app.openFile(path);return;}
  const project=state.project;
  const metrics=kind==="eval"?(await api("evaluation-metrics")).metrics:[];
  if(state.project?.id!==project.id)return;
  let name,options=()=>({});
  const form=modal(`Add ${item.title}`,item.description,"Add component",async()=>{
    const created={project:project.id,kind,name:name.value,...options()};
    if(item.command) {
      const job=await app.command({action:"add",...created});
      state.callbacks.set(job.id,()=>showCreated(created,point));
    } else {
      const result=await api("component","POST",created);
      await showCreated(created,point);status(`Created ${result.path}. Edit it to describe what it does.`);
    }
  });
  name=field(form,"Name","",{required:true,pattern:"[a-z][a-z0-9_\\-]{0,62}",maxLength:63,placeholder:"my_"+kind});
  options=componentFields(kind,form,{files:project.files,language:project.language,metrics});
}

/** Core components exist once, so choosing one opens its file. */
function coreFile(item) {
  if(item.kind==="agent")return projectRoot(state.project);
  if(item.kind!=="dependencies")return item.path;
  const path=["go.mod","package.json","pyproject.toml"].find(name=>state.project.files.includes(name));
  if(!path)throw new Error("This project has no dependencies file yet. Harnest creates it with the first tool.");
  return path;
}

/** Load the new files and show a dropped component where the user dropped it. */
async function showCreated({project,kind,name},point) {
  if(state.project?.id!==project)return;
  await app.refreshProject();
  if(!point||state.project?.id!==project)return;
  const node=createdNode(state.project.files,kind,name);
  if(!node)return;
  const key=`layout:${project}:architecture:categories`,positions=preference(key)||{};
  positions[node]={x:point.x-110,y:point.y-52};preference(key,positions);
  // A dropped component must not disappear inside a closed category.
  const expanded=new Set(preference(`expanded:${project}`)||[]);
  expanded.add(`category:${kind}`);preference(`expanded:${project}`,[...expanded]);
  app.renderCanvas();
}

/** Review an agent's AG-UI transport policy before applying source changes. */
async function configureTransports() {
  if(state.dirty) throw new Error("Save your source edits before configuring transports.");
  const project=state.project.id, current=await api("transports?project="+encodeURIComponent(project));
  if(state.project?.id!==project)return;
  let choice;
  const form=modal("AG-UI transport",`Configure ${current.path}. AG-UI sends text, tool calls, structured state, results, and resumable actions over SSE. Rebuild and restart after applying changes.`,"Review change",async()=>{
    const proposed=await api("transports/preview","POST",{project,agui:choice.value==="true"});
    app.proposalCard(project,proposed);app.showSide("assistant");
  });
  choice=select(form,"AG-UI endpoint",[["true","Enabled · POST /agui"],["false","Disabled"]],String(current.agui!==false));
  if(typeof current.agui==="string")form.append(el("p",`Current value uses ${current.agui}. Applying a choice replaces this environment reference with an explicit boolean.`));
}

/** Create arbitrary native text contracts for supported capabilities beyond the starter palette. */
function newFile() {
  if(!state.project) return;
  let path;
  const project=state.project.id;
  const form=modal("Create a source file","Add code, YAML, JSON, Markdown, or other text source inside this agent.","Create file",async()=>{
    const text=path.value.endsWith(".json")?"{}\n":"";
    await api("files","PUT",{project,files:[{path:path.value,text,revision:""}]});
    await app.refreshProject();await app.openFile(path.value);
  });
  path=field(form,"Relative path","",{required:true,placeholder:"lib/orders.go"});
}

/** Preview the full source package and possible references before archiving a capability. */
async function deleteCapability(node) {
  if(state.dirty) throw new Error("Save your source edits before deleting a capability.");
  const project=state.project.id;
  const preview=await api("capabilities/delete-preview","POST",{project,path:node.path});
  const form=modal("Delete capability",`${preview.path} will be removed from this project. You can restore its source from Recently deleted.`,"Delete capability",async()=>{
    if(state.dirty) throw new Error("Save your source edits before deleting a capability.");
    await api("capabilities/delete","POST",{project,path:preview.path,revision:preview.revision});
    if(state.project?.id===project) {
      forgetDeletedSource(preview.path);await app.refreshProject();app.showSide("assistant");
      status(`Deleted ${preview.path}. Restore it from Recently deleted.`);
    }
  });
  form.append(el("p",`${preview.files.length} file${preview.files.length===1?"":"s"} will be removed:`));
  for(const path of preview.files) form.append(el("div",path,"proposal-path"));
  if(preview.references.length) form.append(el("p",`Possible references in: ${preview.references.join(", ")}. Explicit imports, graph nodes, and other code references are not rewritten. Update them and build the agent to validate the change.`,"empty-note"));
}

/** Remove deleted paths from editor state and model context without touching unrelated buffers. */
function forgetDeletedSource(path) {
  const affected=value=>value===path||value.startsWith(path+"/");
  state.context=new Set([...state.context].filter(value=>!affected(value)));
  if(state.document && affected(state.document.path)) {state.document=null;state.fileRequest++;app.resetEditor();}
  state.inspectorRequest++;$("inspector-content").replaceChildren();
}

/** Offer durable recovery after refresh or restart, with collision checks owned by the server. */
async function deletedCapabilities() {
  if(!state.project)return;
  const project=state.project.id;
  const result=await api(`capabilities/deleted?project=${encodeURIComponent(project)}`);
  const form=modal("Recently deleted","Tools, skills, and other agent components removed in Studio. Restore their files to the original location without overwriting existing source.","Close",async()=>{},false,{cancel:false});
  if(!result.items.length)form.append(el("p","Nothing to restore. Components you remove in Studio will appear here.","empty-note"));
  for(const item of result.items) {
    const row=el("div","","dialog-field"), failure=el("p","","dialog-error");
    const restore=button(`Restore ${item.path}`,async()=>{
      if(state.dirty)throw new Error("Save your source edits before restoring a capability.");
      restore.disabled=true;failure.textContent="";
      try {await api("capabilities/restore","POST",{project,identity:item.identity});row.remove();if(state.project?.id===project)await app.refreshProject();status(`Restored ${item.path}.`);}
      catch(problem){failure.textContent=problem.message;restore.disabled=false;}
    },"button secondary");
    row.append(el("div",`${item.files.length} file${item.files.length===1?"":"s"} · ${new Date(item.deleted_at).toLocaleString()}`),restore,failure);form.append(row);
  }
}

return {addComponent,configureTransports,newFile,deleteCapability,forgetDeletedSource,deletedCapabilities};
}
