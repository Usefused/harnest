import assert from 'node:assert/strict';
import test from 'node:test';
import {componentFields,cronFields,evaluationFields,checkFields} from '../../internal/studio/assets/ui_packs/default/assets/components.js';
import {createdNode} from '../../internal/studio/assets/ui_packs/default/assets/capabilities.js';

class Element extends EventTarget {
  children=[];value='';hidden=false;
  constructor(tag){super();this.tag=tag;}
  setAttribute(name,value){this[name]=String(value);}
  append(...nodes){for(const node of nodes){node.parentElement=this;this.children.push(node);if(this.tag==='select'&&this.children.length===1)this.value=node.value;}}
}
globalThis.document={createElement:tag=>new Element(tag)};
const controls=form=>form.children.filter(node=>node.tag==='label').map(node=>node.children[1]);

const change=(control,value)=>{control.value=value;control.dispatchEvent(new Event('change'));};

test('the schedule form offers the triggers of the command line and submits only the chosen one',()=>{
  const form=new Element('form'),read=cronFields(form,['tasks/report.py','tasks/_private.py','tools/lookup.py'],'python');
  const [target,schedule,task,managed]=controls(form);
  assert.deepEqual(target.children.map(node=>node.value),['schedule','prompt','task','function']);
  assert.deepEqual(task.children.map(node=>node.value),['report']);
  assert.deepEqual(read(),{target:'schedule',schedule:'0 9 * * *'});
  assert.equal(task.parentElement.hidden,true);assert.equal(managed.disabled,true);
  change(target,'task');managed.value='agent';
  assert.equal(schedule.disabled,true);assert.equal(task.required,true);
  assert.deepEqual(read(),{target:'task',agent_managed:true,task:'report'});
  change(target,'prompt');managed.value='code';
  assert.deepEqual(read(),{target:'prompt',agent_managed:false});
});

test('the schedule form leaves out what a project cannot use',()=>{
  const form=new Element('form');cronFields(form,[],'go');
  assert.deepEqual(controls(form)[0].children.map(node=>node.value),['schedule','prompt']);
});

test('each component asks only for what the author decides',()=>{
  for(const kind of ['tool','task','subagent','skill']) {
    const form=new Element('form'),read=componentFields(kind,form);
    assert.deepEqual(controls(form),[]);assert.deepEqual(read(),{});
  }
  const form=new Element('form'),read=componentFields('mcp',form),[url,token]=controls(form);
  url.value='https://mcp.example';token.value='CRM_TOKEN';
  assert.deepEqual(read(),{url:'https://mcp.example',token_env:'CRM_TOKEN'});
});

test('evaluation choices come from the command line',()=>{
  const form=new Element('form'),metrics=[{id:'response_match_score',label:'Response similarity',backend:'local comparison'},{id:'custom',label:'Custom metric',backend:'code'}];
  const read=evaluationFields(form,metrics);
  assert.deepEqual(controls(form)[0].children.map(node=>node.value),['response_match_score','custom']);
  assert.deepEqual(read(),{metric:'response_match_score'});
});

test('checks submit the trajectory option only for evaluations',()=>{
  const form=new Element('form'),action={value:'test'},read=checkFields(form,action),[trajectory]=controls(form);
  assert.equal(trajectory.disabled,true);assert.deepEqual(read(),{});
  action.value='eval';form.dispatchEvent(new Event('change'));trajectory.value='strict';
  assert.equal(trajectory.disabled,false);assert.deepEqual(read(),{eval_trajectory:'strict'});
});

test('a new component is found on the canvas in every language',()=>{
  const files=['tools/find_order.ts','subagents/refunds/instructions.md','skills/triage/SKILL.md','extensions/slack/extension.yaml'];
  assert.equal(createdNode(files,'tool','find-order'),'tools/find_order.ts');
  assert.equal(createdNode(files,'subagent','refunds'),'subagents/refunds/instructions.md');
  assert.equal(createdNode(files,'skill','triage'),'folder:skills/triage/');
  assert.equal(createdNode(files,'tool','missing'),null);
});
