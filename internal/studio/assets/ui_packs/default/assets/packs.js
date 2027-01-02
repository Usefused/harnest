/** Browse and install the resources of company packs. */
import {$, el, status, button, field, modal, renderDiff} from "./ui.js";

/** Share the open project through app, and return the actions other screens use. */
export function createPacks(app) {
const {state,api}=app;

/** Present installed company catalogs without exposing arbitrary executable UI plugins. */
async function showPacks() {
  const result=await api("packs"),form=modal("Company resources","Components, services, skills and settings that your company offers for its agents.","Close",()=>{},true,{cancel:false});
  if(!result.resources.length){form.append(el("p","This Studio has no company resources. A company adds them in the studio folder of its pack agent.","empty-note"));return;}
  const search=field(form,"Find a resource","",{placeholder:"Search templates, tools, skills…"}),list=el("div","","pack-resources");form.append(list);
  const render=()=>{
    list.replaceChildren();
    for(const item of result.resources.filter(item=>`${item.title} ${item.description} ${item.kind} ${item.pack}`.toLowerCase().includes(search.value.toLowerCase()))) {
      const card=el("section","","pack-resource");card.append(el("h3",item.title),el("p",`${item.pack} · ${item.version} · ${item.kind}`,"small muted"),el("p",item.description));
      if(item.kind==="builder-skill")card.append(el("span","Active builder guidance","tag"));
      else {
        const install=button(item.creates_agent?"Add to this agent…":"Review installation…",()=>previewPack(item));install.disabled=!state.project;
        if(item.creates_agent)card.append(button("Create agent…",()=>createPackAgent(item)));
        card.append(install);
      }
      list.append(card);
    }
    if(!list.children.length)list.append(el("p","No matching resources.","empty-note"));
  };
  search.addEventListener("input",render);render();
}

/** Capture the new agent destination before requesting a source-only template preview. */
function createPackAgent(item) {
  let name,directory;
  const form=modal(item.title,"The new agent is made from your company’s original, with the files of this template added. Review them before creating the folder.","Review template",async()=>{
    const proposal=await api("packs/preview","POST",{resources:[item.id],name:name.value,directory:directory.value});
    reviewPack(proposal);return false;
  });
  name=field(form,"Agent name","",{required:true,pattern:"[a-z][a-z0-9\\-]{0,62}",placeholder:"my-agent"});
  directory=field(form,"Parent folder",state.workspace.path,{required:true});
}

/** Keep unsaved editor changes out of pack mutation, just like ordinary source proposals. */
async function previewPack(item) {
  if(state.dirty)throw new Error("Save your source changes before installing a pack resource.");
  const proposal=await api("packs/preview","POST",{project:state.project.id,resources:[item.id]});
  reviewPack(proposal);
}

/** Apply a server-owned pack snapshot only after reviewing its native source diff. */
function reviewPack(proposal) {
  if(!proposal.files.length) {
    modal("Already up to date",proposal.summary,"Done",()=>{},false,{cancel:false});
    $("dialog").classList.add("pack-current-dialog");
    return;
  }
  const form=modal("Review pack changes",proposal.summary,"Apply changes",async()=>{
    if(state.dirty)throw new Error("Save your source changes before applying a pack resource.");
    const result=await api("packs/apply","POST",{review:proposal.review});
    const summary=`Applied ${proposal.resources.join(", ")} successfully to ${result.project}.`;
    app.builderConversation(result.project).history.push({role:"assistant",text:summary.slice(0,8000)});
    app.message(summary,"applied-note",result.project);
    try {await app.refreshWorkspace();await app.openProject(result.project,true);status("Pack changes applied successfully.");}
    catch(problem){status(`Pack changes were saved, but the view could not refresh: ${problem.message}`);}
  },true);
  $("dialog").classList.add("pack-review-dialog");
  const sourceFiles=proposal.files.filter(file=>file.path!=="harnest-studio.lock");
  const receipt=proposal.files.find(file=>file.path==="harnest-studio.lock");
  if(sourceFiles.length) {
    const tabs=el("div","","review-tabs"),preview=el("div","","review-diff");form.append(tabs,preview);
    const choose=file=>{renderDiff(preview,file);for(const tab of tabs.children)tab.classList.toggle("active",tab.textContent===file.path);};
    for(const file of sourceFiles)tabs.append(button(file.path,()=>choose(file),""));
    choose(sourceFiles[0]);
  } else form.append(el("p","Your agent files are unchanged. Only the installed pack record will be updated.","pack-review-note"));
  if(receipt) {
    const details=el("details","","pack-receipt"),preview=el("div","","review-diff");
    details.append(el("summary","Installation record · harnest-studio.lock"),preview);
    details.addEventListener("toggle",()=>{if(details.open&&!preview.children.length)renderDiff(preview,receipt);});
    form.append(details);
  }
}

/** Company resources appear beside native components and use the same catalog as the builder. */
function renderPackLibrary(host,search) {
  const groups=new Map();
  for(const item of state.workspace?.packs||[]) {
    if(item.kind==="builder-skill"||!`${item.title} ${item.description} ${item.pack}`.toLowerCase().includes(search))continue;
    if(!groups.has(item.pack)){const group=el("section","","library-group");group.append(el("h3",item.pack));host.append(group);groups.set(item.pack,group);}
    const card=button("",()=>item.creates_agent?createPackAgent(item):previewPack(item),"palette-card");
    card.title=item.description;card.disabled=!item.creates_agent&&!state.project;
    card.append(el("span","▧","palette-icon"),el("strong",item.title));groups.get(item.pack).append(card);
  }
}

return {showPacks,createPackAgent,previewPack,reviewPack,renderPackLibrary};
}
