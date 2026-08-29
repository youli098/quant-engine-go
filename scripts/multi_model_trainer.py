#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
多模型训练器 v2.0
训练5个独立LightGBM模型，每个对应一个标签维度
"""
import json, os, sys, time, pickle, warnings
import numpy as np
import lightgbm as lgb
from sklearn.model_selection import KFold
from sklearn.metrics import classification_report, mean_squared_error
import gc

warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
INPUT_LABELS = os.path.join(BASE, 'ml_v7_results', 'multi_labels.pkl')
OUTPUT_DIR = os.path.join(BASE, 'ml_v7_results')
os.makedirs(OUTPUT_DIR, exist_ok=True)

# 训练参数
MAX_TRAIN_SAMPLES = 800000
MAX_VAL_SAMPLES = 100000
RANDOM_SEED = 42

np.random.seed(RANDOM_SEED)

# 模型配置
MODEL_CONFIGS = {
    'direction': {
        'type': 'multiclass',
        'num_class': 5,  # SL, WL, HOLD, WS, SS
        'n_estimators': 800,
        'max_depth': 7,
        'learning_rate': 0.03,
        'num_leaves': 127,
        'min_child_samples': 30,
        'subsample': 0.8,
        'colsample_bytree': 0.8,
        'reg_alpha': 0.5,
        'reg_lambda': 2.0,
        'class_weight': 'balanced',
    },
    'strength': {
        'type': 'regression',
        'n_estimators': 600,
        'max_depth': 6,
        'learning_rate': 0.03,
        'num_leaves': 63,
        'min_child_samples': 50,
        'subsample': 0.8,
        'colsample_bytree': 0.8,
        'reg_alpha': 1.0,
        'reg_lambda': 3.0,
    },
    'vol_regime': {
        'type': 'multiclass',
        'num_class': 5,  # LV, NV, HV, VE, VC
        'n_estimators': 500,
        'max_depth': 6,
        'learning_rate': 0.03,
        'num_leaves': 63,
        'min_child_samples': 50,
        'subsample': 0.8,
        'colsample_bytree': 0.8,
        'reg_alpha': 0.5,
        'reg_lambda': 2.0,
    },
    'hold_period': {
        'type': 'multiclass',
        'num_class': 4,  # SCALP, INTRADAY, SWING, MULTI_DAY
        'n_estimators': 400,
        'max_depth': 5,
        'learning_rate': 0.03,
        'num_leaves': 31,
        'min_child_samples': 50,
        'subsample': 0.8,
        'colsample_bytree': 0.8,
        'reg_alpha': 0.5,
        'reg_lambda': 2.0,
    },
    'risk_score': {
        'type': 'regression',
        'n_estimators': 500,
        'max_depth': 6,
        'learning_rate': 0.03,
        'num_leaves': 63,
        'min_child_samples': 50,
        'subsample': 0.8,
        'colsample_bytree': 0.8,
        'reg_alpha': 1.0,
        'reg_lambda': 3.0,
    },
}

def prepare_data(cd, phase='train'):
    """准备训练/验证数据"""
    X_list, y_dict = [], {
        'direction': [], 'strength': [], 'vol_regime': [],
        'hold_period': [], 'risk_score': []
    }
    
    for sym in sorted(cd.keys()):
        seg = cd[sym][phase]
        feats = seg['feats']
        labels = seg['labels']
        n = seg['n']
        
        # 过滤无效样本 (HOLD标签且strength=0)
        valid = labels['direction'] != 2  # 非HOLD
        # 也保留部分HOLD样本 (20%)
        hold_idx = np.where(labels['direction'] == 2)[0]
        if len(hold_idx) > 0:
            n_hold_keep = int(len(hold_idx) * 0.2)
            keep_idx = np.random.choice(hold_idx, n_hold_keep, replace=False)
            valid[keep_idx] = True
        
        if valid.sum() < 10:
            continue
        
        X_list.append(feats[valid])
        for key in y_dict:
            y_dict[key].append(labels[key][valid])
    
    if not X_list:
        return None, None
    
    X = np.vstack(X_list)
    y = {k: np.concatenate(v) for k, v in y_dict.items()}
    
    # 采样控制
    if len(X) > MAX_TRAIN_SAMPLES and phase == 'train':
        idx = np.random.choice(len(X), MAX_TRAIN_SAMPLES, replace=False)
        X = X[idx]
        y = {k: v[idx] for k, v in y.items()}
    elif len(X) > MAX_VAL_SAMPLES and phase == 'oos':
        idx = np.random.choice(len(X), MAX_VAL_SAMPLES, replace=False)
        X = X[idx]
        y = {k: v[idx] for k, v in y.items()}
    
    return X, y

def train_model(name, config, X_train, y_train, X_val, y_val):
    """训练单个模型"""
    print(f"\n  训练 {name} ({config['type']})...")
    
    if config['type'] == 'multiclass':
        model = lgb.LGBMClassifier(
            objective='multiclass',
            num_class=config['num_class'],
            n_estimators=config['n_estimators'],
            max_depth=config['max_depth'],
            learning_rate=config['learning_rate'],
            num_leaves=config['num_leaves'],
            min_child_samples=config['min_child_samples'],
            subsample=config['subsample'],
            colsample_bytree=config['colsample_bytree'],
            reg_alpha=config['reg_alpha'],
            reg_lambda=config['reg_lambda'],
            verbose=-1,
            n_jobs=-1,
            random_state=RANDOM_SEED,
        )
        model.fit(X_train, y_train,
                  eval_set=[(X_val, y_val)],
                  eval_metric='multi_logloss',
                  callbacks=[lgb.early_stopping(50), lgb.log_evaluation(0)])
        
        # 评估
        pred_val = model.predict(X_val)
        acc = (pred_val == y_val).mean()
        print(f"    OOS准确率: {acc*100:.1f}%")
        
    elif config['type'] == 'regression':
        model = lgb.LGBMRegressor(
            objective='regression',
            n_estimators=config['n_estimators'],
            max_depth=config['max_depth'],
            learning_rate=config['learning_rate'],
            num_leaves=config['num_leaves'],
            min_child_samples=config['min_child_samples'],
            subsample=config['subsample'],
            colsample_bytree=config['colsample_bytree'],
            reg_alpha=config['reg_alpha'],
            reg_lambda=config['reg_lambda'],
            verbose=-1,
            n_jobs=-1,
            random_state=RANDOM_SEED,
        )
        model.fit(X_train, y_train,
                  eval_set=[(X_val, y_val)],
                  eval_metric='rmse',
                  callbacks=[lgb.early_stopping(50), lgb.log_evaluation(0)])
        
        # 评估
        pred_val = model.predict(X_val)
        rmse = np.sqrt(mean_squared_error(y_val, pred_val))
        mae = np.mean(np.abs(pred_val - y_val))
        print(f"    OOS RMSE: {rmse:.4f}, MAE: {mae:.4f}")
    
    return model

def export_model_go_format(model, name, feat_count):
    """导出为Go可读的JSON格式"""
    booster = model.booster_
    dump = booster.dump_model()
    
    # 转换为Go结构
    def convert_node(node):
        if 'leaf_value' in node:
            return {'leaf_value': float(node['leaf_value'])}
        out = {
            'split_feature': int(node['split_feature']),
            'threshold': float(node['threshold']),
            'decision_type': node.get('decision_type', '<='),
            'default_left': bool(node.get('default_left', True)),
        }
        if 'left_child' in node:
            out['left_child'] = convert_node(node['left_child'])
        if 'right_child' in node:
            out['right_child'] = convert_node(node['right_child'])
        return out
    
    trees_out = []
    for t in dump['tree_info']:
        trees_out.append({'tree_structure': convert_node(t['tree_structure'])})
    
    model_json = {
        'name': name,
        'version': 'v7',
        'type': MODEL_CONFIGS[name]['type'],
        'feature_count': feat_count,
        'tree_count': len(trees_out),
        'trees': trees_out,
    }
    
    if MODEL_CONFIGS[name]['type'] == 'multiclass':
        model_json['num_class'] = MODEL_CONFIGS[name]['num_class']
    
    return model_json

def main():
    print("="*60)
    print("多模型训练器 v2.0")
    print("="*60)
    
    # 加载数据
    print("\n[1/5] 加载多标签数据...")
    cd = pickle.load(open(INPUT_LABELS, 'rb'))
    print(f"  加载 {len(cd)} 币")
    
    # 准备数据
    print("\n[2/5] 准备训练/验证数据...")
    X_train, y_train = prepare_data(cd, 'train')
    X_val, y_val = prepare_data(cd, 'oos')
    
    if X_train is None or X_val is None:
        print("  数据准备失败!")
        return
    
    feat_count = X_train.shape[1]
    print(f"  训练集: {X_train.shape[0]}样本, {feat_count}维特征")
    print(f"  验证集: {X_val.shape[0]}样本")
    
    # 训练每个模型
    print("\n[3/5] 训练5个模型...")
    models = {}
    for name, config in MODEL_CONFIGS.items():
        y_tr = y_train[name]
        y_v = y_val[name]
        
        # 对于分类模型，确保标签在有效范围
        if config['type'] == 'multiclass':
            valid_tr = y_tr < config['num_class']
            valid_v = y_v < config['num_class']
            if not valid_tr.all():
                X_train_c = X_train[valid_tr]
                y_tr = y_tr[valid_tr]
            else:
                X_train_c = X_train
            if not valid_v.all():
                X_val_c = X_val[valid_v]
                y_v = y_v[valid_v]
            else:
                X_val_c = X_val
        else:
            X_train_c = X_train
            X_val_c = X_val
        
        model = train_model(name, config, X_train_c, y_tr, X_val_c, y_v)
        models[name] = model
        gc.collect()
    
    # 导出模型
    print("\n[4/5] 导出模型...")
    for name, model in models.items():
        model_json = export_model_go_format(model, name, feat_count)
        out_path = os.path.join(OUTPUT_DIR, f'model_{name}.json')
        with open(out_path, 'w', encoding='utf-8') as f:
            json.dump(model_json, f, ensure_ascii=False)
        fsize = os.path.getsize(out_path) / 1024 / 1024
        print(f"  {name}: {out_path} ({fsize:.1f}MB)")
    
    # 保存Python模型 (用于回测)
    print("\n[5/5] 保存Python模型...")
    pickle.dump(models, open(os.path.join(OUTPUT_DIR, 'models_v7.pkl'), 'wb'))
    
    # 汇总
    print("\n" + "="*60)
    print("训练完成!")
    print(f"  模型数: {len(models)}")
    print(f"  特征维度: {feat_count}")
    print(f"  输出目录: {OUTPUT_DIR}")
    print("="*60)

if __name__ == '__main__':
    main()
