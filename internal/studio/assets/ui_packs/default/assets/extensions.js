/** Install, create and configure Harnest extensions. */
import {$, el, status, button, field, select, modal} from "./ui.js";

/** Share the open project through app, and return the actions other screens use. */
export function createExtensions(app) {
const {state,api}=app;

/** Show installed packages with source-backed configuration and CLI-owned lifecycle actions. */
async function extensionPanel() {
  const project=state.project.id;
  const form=modal("Harnest extensions","Install packages, inspect capabilities, and edit each extension’s native configuration.","Done",()=>{},true);
  const actions=el("div","","folder-controls");
  actions.append(button("Install extension…",()=>installExtension(project)),button("Create extension…",()=>app.addComponent("extension")),button("Sync dependencies",()=>syncDependencies(project)));
  form.append(actions);
  form.append(el("h3","Installed in this agent"));
  const list=el("div","","extension-list");form.append(list);
  const result=await api("extensions?project="+encodeURIComponent(project));
  if(!form.isConnected)return;
  if(!result.extensions.length)list.append(el("p","No extensions installed yet.","empty-note"));
  for(const item of result.extensions) {
    const card=el("section","","extension-card");card.append(el("h3",item.name+" "+item.version),el("p",item.error||item.capabilities.join(" · ")||"No capabilities declared","small muted"));
    const source=select(card,"Extension source",item.files.map(path=>[path,path.split("/").slice(2).join("/ ")]));
    card.append(button("Configure "+item.name,async()=>{if(!app.canLeave())return;$("dialog").close();await app.openFile(item.manifest,true);}));
    card.append(button("Edit selected source",async()=>{if(!app.canLeave())return;$("dialog").close();await app.openFile(source.value,true);}));
    list.append(card);
  }
}

/** Copy a selected local directory and preserve the CLI's no-overwrite policy. */
function installExtension(project,initial="") {
  let source;
  const form=modal("Install a Harnest extension","Choose an extension folder on this computer. Existing extensions are never overwritten. Sync dependencies after installation.","Install extension",async()=>{
    const job=await app.command({action:"install-extension",project,name:source.value});
    state.callbacks.set(job.id,async()=>{if(state.project?.id===project)await app.refreshProject();status("Extension installed. Open Extensions to configure it and sync dependencies.");});
  });
  source=field(form,"Extension folder",initial,{required:true,placeholder:"/path/to/extension"});
  form.append(button("Browse local extension…",()=>app.chooseFolder("Choose an extension folder",source.value.startsWith("/")?source.value:state.workspace.path,path=>{installExtension(project,path);return false;},()=>installExtension(project,source.value))));
}

/** Keep environment maintenance beside extension installation, with its own confirmation. */
function syncDependencies(project) {
  modal("Sync dependencies","Write the current Harnest SDK into this project for its Go, Node.js and Python units.","Sync dependencies",async()=>{
    if(state.dirty)throw new Error("Save your source changes before syncing dependencies.");
    await app.command({action:"sync",project});
  });
}

return {extensionPanel,installExtension,syncDependencies};
}
