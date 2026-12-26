import assert from 'node:assert/strict';
import test from 'node:test';
import {routeValue,workflowStatus} from '../../internal/studio/assets/ui_packs/default/assets/workflow.js';

test('an unchanged route keeps its type and an empty one always continues',()=>{
  assert.equal(routeValue('true',true),true);
  assert.equal(routeValue('false',true),'false');
  assert.equal(routeValue(' refund ',null),'refund');
  assert.equal(routeValue('  ','refund'),null);
});

test('the status names steps that nothing leads to',()=>{
  assert.match(workflowStatus('agent.py',[]),/saved to agent\.py/);
  assert.match(workflowStatus('agent.py',['b','c']),/Connect b, c before/);
});
